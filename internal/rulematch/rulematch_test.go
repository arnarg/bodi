package rulematch

import (
	"strings"
	"testing"
	"time"

	"github.com/arnarg/bodi/internal/chat"
)

func compile(t *testing.T, s Spec) *Matcher {
	t.Helper()
	m, err := Compile(s)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestNormalize(t *testing.T) {
	s, err := Spec{
		LinkHosts:  []string{"https://www.Instagram.com/reel/x", "instagr.am", "*.instagram.com", "youtu.be:443"},
		Attachment: "Image",
		Keywords:   []string{"  Recipe  idea ", "recipe idea"},
	}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(s.LinkHosts, ","); got != "instagram.com,instagr.am,youtu.be" {
		t.Errorf("hosts = %s", got)
	}
	if s.Attachment != "image" || len(s.Keywords) != 1 || s.Keywords[0] != "Recipe idea" {
		t.Errorf("spec = %+v", s)
	}
	for _, bad := range []Spec{
		{},
		{LinkHosts: []string{"localhost"}},
		{LinkHosts: []string{"has space.com"}},
		{Attachment: "video"},
		{Keywords: []string{"!!"}},
		{Regex: "("},
		{Regex: strings.Repeat("a", MaxRegex+1)},
	} {
		if _, err := bad.Normalize(); err == nil {
			t.Errorf("%+v: no error", bad)
		}
	}
}

func TestMatchLinkHosts(t *testing.T) {
	m := compile(t, Spec{LinkHosts: []string{"instagram.com"}})
	for text, want := range map[string]bool{
		"look https://www.instagram.com/reel/abc":  true,
		"https://instagram.com/p/x?igsh=1":         true,
		"(https://m.instagram.com/p/x)":            true,
		"www.instagram.com/reel/abc":               true,
		"HTTPS://WWW.INSTAGRAM.COM/REEL":           true,
		"https://notinstagram.com/x":               false,
		"https://instagram.com.evil.example/x":     false,
		"instagram.com/reel/abc without a scheme":  false,
		"we talked about instagram yesterday":      false,
		"https://example.com/?u=https://instagram": false,
	} {
		if got := m.Match(Message{Text: text}); got != want {
			t.Errorf("%q: got %v, want %v", text, got, want)
		}
	}
}

func TestMatchKeywordsAndTranscripts(t *testing.T) {
	m := compile(t, Spec{Keywords: []string{"innkaupalisti", "shopping list"}})
	for text, want := range map[string]bool{
		"Add milk to the Shopping-List": true,
		"INNKAUPALISTI!":                true,
		"shopping lists":                false,
		"listi":                         false,
	} {
		if got := m.Match(Message{Text: text}); got != want {
			t.Errorf("%q: got %v, want %v", text, got, want)
		}
	}
	accented := compile(t, Spec{Keywords: []string{"Bóði"}})
	if !accented.Match(Message{Text: "hey bodi"}) {
		t.Error("accents should be folded")
	}
	voice := Message{Attachments: []chat.Attachment{{ContentType: "audio/aac", Transcript: "put eggs on the shopping list"}}}
	if !m.Match(voice) {
		t.Error("keywords should match a voice transcript")
	}
}

func TestMatchAttachmentsAndAll(t *testing.T) {
	img := chat.Attachment{ContentType: "image/jpeg"}
	pdf := chat.Attachment{ContentType: "application/pdf"}
	voice := chat.Attachment{ContentType: "audio/aac"}
	cases := []struct {
		kind string
		att  chat.Attachment
		want bool
	}{
		{AttachImage, img, true}, {AttachImage, pdf, false},
		{AttachVoice, voice, true}, {AttachVoice, img, false},
		{AttachFile, pdf, true}, {AttachFile, img, false},
		{AttachAny, voice, true},
	}
	for _, c := range cases {
		m := compile(t, Spec{Attachment: c.kind})
		if got := m.Match(Message{Attachments: []chat.Attachment{c.att}}); got != c.want {
			t.Errorf("%s vs %s: got %v", c.kind, c.att.ContentType, got)
		}
	}
	if compile(t, Spec{Attachment: AttachAny}).Match(Message{Text: "no files"}) {
		t.Error("any attachment matched a message without one")
	}
	// Every field that is set must match.
	both := compile(t, Spec{Attachment: AttachImage, Keywords: []string{"recipe"}})
	if both.Match(Message{Text: "recipe"}) || !both.Match(Message{Text: "a recipe", Attachments: []chat.Attachment{img}}) {
		t.Error("fields should combine with and")
	}
}

func TestMatchRegex(t *testing.T) {
	m := compile(t, Spec{Regex: `(?i)\bTODO:`})
	if !m.Match(Message{Text: "todo: call mom"}) || m.Match(Message{Text: "nothing to do"}) {
		t.Error("regex")
	}
}

func TestDescribe(t *testing.T) {
	cases := map[string]Spec{
		"links to instagram.com or instagr.am from Arnar":          {LinkHosts: []string{"instagram.com", "instagr.am"}},
		"photos from anyone":                                       {Attachment: "image"},
		`messages with the words "recipe" from Arnar`:              {Keywords: []string{"recipe"}},
		`messages with photos and the words "receipt" from anyone`: {Attachment: "image", Keywords: []string{"receipt"}},
	}
	for want, s := range cases {
		from := ""
		if strings.Contains(want, "Arnar") {
			from = "Arnar"
		}
		if got := compile(t, s).Describe(from); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestLimiter(t *testing.T) {
	var l Limiter
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	for i := range 3 {
		if ok, _ := l.Allow("r", 3, t0.Add(time.Duration(i)*time.Minute)); !ok {
			t.Fatalf("firing %d refused", i)
		}
	}
	ok, report := l.Allow("r", 3, t0.Add(10*time.Minute))
	if ok || !report {
		t.Fatalf("4th: ok=%v report=%v", ok, report)
	}
	if ok, report := l.Allow("r", 3, t0.Add(11*time.Minute)); ok || report {
		t.Fatal("a second refusal within the hour should not be reported")
	}
	if ok, _ := l.Allow("other", 3, t0.Add(11*time.Minute)); !ok {
		t.Fatal("keys are separate")
	}
	if ok, _ := l.Allow("r", 3, t0.Add(time.Hour+time.Second)); !ok {
		t.Fatal("the first firing should have left the window")
	}
	l.Forget("r")
	if ok, _ := l.Allow("r", 1, t0.Add(time.Hour+2*time.Second)); !ok {
		t.Fatal("Forget should reset the count")
	}
}
