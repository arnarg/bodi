// Package app wires bodi together: database, core store, LLM, transport,
// modules, tool registry, profiles, bot and scheduler.
package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/bot"
	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/chat/console"
	"github.com/arnarg/bodi/internal/chat/signalcli"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/database"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/modules/meals"
	"github.com/arnarg/bodi/internal/modules/memory"
	"github.com/arnarg/bodi/internal/modules/people"
	"github.com/arnarg/bodi/internal/modules/reminders"
	"github.com/arnarg/bodi/internal/modules/rules"
	"github.com/arnarg/bodi/internal/modules/web"
	"github.com/arnarg/bodi/internal/profile"
	"github.com/arnarg/bodi/internal/sched"
	"github.com/arnarg/bodi/internal/store"
)

// Factories lists every module bodi can run. "people" is always enabled;
// the rest are enabled by a section under `modules:`.
var Factories = map[string]module.Factory{
	"people":    people.New,
	"memory":    memory.New,
	"meals":     meals.New,
	"reminders": reminders.New,
	"rules":     rules.New,
	"web":       web.New,
}

// alwaysOn modules need no config section.
var alwaysOn = []string{"people"}

// App holds the wired components.
type App struct {
	Cfg       *config.Config
	DB        *sql.DB
	Store     *store.Store
	LLM       llm.Model // nil without a key
	Transport chat.Transport
	Modules   []module.Module
	Registry  *agent.Registry
	Router    *profile.Router
	Bot       *bot.Bot
	Scheduler *sched.Scheduler
	Log       *slog.Logger
}

// IO is the terminal the console transport uses.
type IO struct {
	In  io.Reader
	Out io.Writer
}

// Options adjusts wiring for tests and CLI commands.
type Options struct {
	Term IO
	LLM  llm.Model // overrides the configured LLM (tests)
}

// New builds every component. Missing secrets degrade features instead of
// failing: without an LLM key the bot only answers "ping".
func New(ctx context.Context, cfg *config.Config, opts Options, log *slog.Logger) (*App, error) {
	db, err := database.Open(cfg.DBPath())
	if err != nil {
		return nil, err
	}
	a := &App{Cfg: cfg, DB: db, Store: store.New(db), Log: log}
	if err := a.init(ctx, opts); err != nil {
		db.Close()
		return nil, err
	}
	return a, nil
}

func (a *App) init(ctx context.Context, opts Options) error {
	cfg := a.Cfg
	if err := database.Migrate(ctx, a.DB); err != nil {
		return err
	}
	if err := a.Store.SeedHousehold(ctx, cfg.Household); err != nil {
		return fmt.Errorf("seed household: %w", err)
	}

	a.LLM = opts.LLM
	if a.LLM == nil {
		if key, err := config.LLMAPIKey(); err != nil {
			a.Log.Warn("LLM disabled", "reason", err)
		} else {
			a.LLM = llm.NewOpenAI(cfg.LLM.BaseURL, key, llm.API(cfg.LLM.API))
		}
	}
	transcriber := a.transcriber(opts)

	switch cfg.Chat.Transport {
	case "signal":
		a.Transport = signalcli.New(signalcli.Options{
			Command: []string{cfg.Signal.Command, "--config", cfg.Signal.ConfigDir}, Account: cfg.Signal.Account,
			BotName: cfg.BotName, AcceptSyncMessages: cfg.Signal.AcceptSyncMessages, Log: a.Log,
		})
	default:
		speaker := ""
		if len(cfg.Household.Members) > 0 {
			speaker = cfg.Household.Members[0].Name
		}
		a.Transport = console.New(console.Options{In: opts.Term.In, Out: opts.Term.Out, Speaker: speaker, BotName: cfg.BotName, Groups: cfg.GroupIDs()})
	}

	// The bot is created before the modules so their Post can refer to it;
	// it's completed once the router exists.
	a.Bot = &bot.Bot{Transport: a.Transport, Store: a.Store, BotName: cfg.BotName, Aliases: cfg.BotAliases, Location: cfg.Location(), Log: a.Log,
		Transcriber: transcriber, TranscribeModel: cfg.LLM.Transcribe.Model, NoticeModel: cfg.LLM.NoticeModel,
		Runner: &agent.Runner{Model: a.LLM, Log: a.Log}, Prompters: map[string]module.Prompter{}, Reactors: map[string]module.ReactionHandler{},
		Readers: map[string]module.ReadHandler{}, Triggerers: map[string]module.Triggerer{}}

	names := slices.Clone(alwaysOn)
	for name := range cfg.Modules {
		if name == "notes" {
			return fmt.Errorf("modules.notes: the notes module is now modules.memory (tools memory.*); its notes are moved over on the first start")
		}
		if _, ok := Factories[name]; !ok {
			return fmt.Errorf("modules.%s: unknown module (have: %s)", name, factoryNames())
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	a.Registry = agent.NewRegistry()
	var jobs []sched.Job
	for _, name := range names {
		node := cfg.Modules[name]
		deps := module.Deps{
			Config: cfg, DB: a.DB, Store: a.Store, LLM: a.LLM, Location: cfg.Location(),
			Log:  a.Log.With("module", name),
			Post: func(ctx context.Context, text string) error { return a.Bot.Post(ctx, name, text) },
			Notify: func(ctx context.Context, conv string, personID int64, n module.Notice) (module.Sent, error) {
				return a.Bot.Notify(ctx, name, conv, personID, n)
			},
		}
		m, err := Factories[name](ctx, deps, &node)
		if err != nil {
			return fmt.Errorf("module %s: %w", name, err)
		}
		for _, t := range m.Tools() {
			if t.Module() != name {
				return fmt.Errorf("module %s: tool %s must be named %s.<tool>", name, t.Name, name)
			}
			if err := a.Registry.Add(t); err != nil {
				return fmt.Errorf("module %s: %w", name, err)
			}
		}
		for _, j := range m.Jobs() {
			if err := j.Validate(); err != nil {
				return fmt.Errorf("module %s: %w", name, err)
			}
			jobs = append(jobs, j)
		}
		if p, ok := m.(module.Prompter); ok {
			a.Bot.Prompters[name] = p
		}
		if r, ok := m.(module.ReactionHandler); ok {
			a.Bot.Reactors[name] = r
		}
		if r, ok := m.(module.ReadHandler); ok {
			a.Bot.Readers[name] = r
		}
		if t, ok := m.(module.Triggerer); ok {
			a.Bot.Triggerers[name] = t
		}
		a.Modules = append(a.Modules, m)
	}

	router, err := profile.Build(cfg, a.Registry)
	if err != nil {
		return err
	}
	a.Router = router
	a.Bot.Router = router
	if len(router.Profiles()) == 0 {
		a.Log.Warn("no profiles configured: every conversation will be ignored")
	}
	a.Scheduler = &sched.Scheduler{Jobs: jobs, Location: cfg.Location(), State: a.Store, Log: a.Log}
	return nil
}

func factoryNames() string {
	var out []string
	for n := range Factories {
		out = append(out, n)
	}
	sort.Strings(out)
	return fmt.Sprint(out)
}

// Close releases resources.
func (a *App) Close() error { return a.DB.Close() }

// Serve runs the bot, the scheduler and the health endpoint until ctx
// ends. With the console transport, EOF on stdin ends Serve.
func (a *App) Serve(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return a.serveHealth(ctx) })
	g.Go(func() error { return a.Scheduler.Run(ctx) })
	g.Go(func() error {
		err := a.Bot.Serve(ctx)
		if a.Cfg.Chat.Transport == "console" && err == nil {
			return errStdinClosed // EOF: stop everything
		}
		return err
	})
	err := g.Wait()
	if errors.Is(err, errStdinClosed) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

var errStdinClosed = errors.New("stdin closed")

func (a *App) serveHealth(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := a.DB.PingContext(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		body := map[string]any{"ok": true, "transport": a.Transport.Name()}
		if t, ok := a.Transport.(*signalcli.Transport); ok {
			up, since, restarts := t.Status()
			body["signal_cli"] = map[string]any{"up": up, "since": since, "restarts": restarts}
			if !up {
				body["ok"] = false
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		writeJSON(w, body)
	})
	srv := &http.Server{Addr: a.Cfg.ListenAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	case err := <-errc:
		return fmt.Errorf("health endpoint %s: %w", a.Cfg.ListenAddr, err)
	}
}

// transcriber is the client for llm.transcribe (its own API and key, by
// default the chat model's). nil when transcription is off, or when it
// uses the chat API and that key is missing. A transcription API of its
// own (llm.transcribe.base_url) may go without a key, as a local server
// does.
func (a *App) transcriber(opts Options) llm.Transcriber {
	t := a.Cfg.LLM.Transcribe
	if t.Model == "" {
		return nil
	}
	if opts.LLM != nil {
		tr, _ := opts.LLM.(llm.Transcriber) // test fakes
		return tr
	}
	key, err := config.Secret(a.Cfg.LLM.TranscribeAPIKeyEnv())
	if err != nil {
		if t.BaseURL == "" {
			a.Log.Warn("voice transcription disabled", "reason", err)
			return nil
		}
		a.Log.Info("voice transcription without an API key", "reason", err, "url", t.BaseURL)
	}
	return llm.NewTranscriber(a.Cfg.LLM.TranscribeURL(), key, t.Upload == config.UploadMultipart)
}
