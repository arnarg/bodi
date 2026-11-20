// Command bodi is a household chat bot on Signal: one account, several
// profiles (a meal planner in the family group, a personal assistant in
// direct chats, …) built from feature modules.
//
//	bodi [-config bodi.yaml] [-transport console|signal] serve   run the bot (default)
//	bodi [-config bodi.yaml] check                                probe the LLM config, modules and signal-cli
//	bodi [-config bodi.yaml] tools                                show profiles, routing and allowed tools
//	bodi [-config bodi.yaml] job <name>                           run a scheduled job once (e.g. meals.sync)
//	bodi [-config bodi.yaml] signal-cli <args…>                   run signal-cli on bodi's account (register, verify, listGroups, …)
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/arnarg/bodi/internal/app"
	"github.com/arnarg/bodi/internal/config"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "bodi:", err)
		os.Exit(1)
	}
}

func run() error {
	cfgPath := flag.String("config", envOr("BODI_CONFIG", "bodi.yaml"), "config file")
	transport := flag.String("transport", "", "override chat.transport (console|signal)")
	verbose := flag.Bool("v", false, "debug logging")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: bodi [flags] [serve|check|tools|job <name>|signal-cli <args…>]\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	cmd := flag.Arg(0)
	if cmd == "" {
		cmd = "serve"
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *transport != "" {
		cfg.Chat.Transport = *transport
	}

	if cmd == "signal-cli" {
		return signalCLI(cfg, flag.Args()[1:])
	}

	// The console transport owns the terminal, so logs go to a file then.
	var logOut io.Writer = os.Stderr
	if cmd == "serve" && cfg.Chat.Transport == "console" {
		f, err := os.OpenFile(filepath.Join(cfg.DataDir, "bodi.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
		if err != nil {
			return err
		}
		defer f.Close()
		logOut = f
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewJSONHandler(logOut, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	a, err := app.New(ctx, cfg, app.Options{Term: app.IO{In: os.Stdin, Out: os.Stdout}}, log)
	if err != nil {
		return err
	}
	defer a.Close()

	switch cmd {
	case "serve":
		return a.Serve(ctx)
	case "tools":
		fmt.Print(a.Tools())
		return nil
	case "job":
		if flag.NArg() < 2 {
			return fmt.Errorf("usage: bodi job <name>")
		}
		return a.RunJob(ctx, flag.Arg(1))
	case "check":
		failed := false
		for _, r := range a.Check(ctx) {
			mark := "✓"
			switch {
			case r.Skip:
				mark = "-"
			case !r.OK:
				mark, failed = "✗", true
			}
			fmt.Printf("%s %-36s %s\n", mark, r.Name, r.Info)
		}
		if failed {
			return fmt.Errorf("some checks failed")
		}
		return nil
	default:
		flag.Usage()
		return fmt.Errorf("unknown command %q", cmd)
	}
}

// signalCLI runs signal-cli against bodi's data directory and account,
// for registration and inspection. Stop the service first: signal-cli
// doesn't support two processes on one data directory.
func signalCLI(cfg *config.Config, args []string) error {
	if err := os.MkdirAll(cfg.Signal.ConfigDir, 0o700); err != nil {
		return err
	}
	argv := []string{"--config", cfg.Signal.ConfigDir}
	if cfg.Signal.Account != "" {
		argv = append(argv, "-a", cfg.Signal.Account)
	}
	c := exec.Command(cfg.Signal.Command, append(argv, args...)...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run()
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
