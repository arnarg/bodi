// Package rulematch decides whether a message matches a rule's matcher
// (docs/modules/rules.md): which messages wake the bot in a conversation
// where nobody addressed it. Core uses it for profile rules from config,
// and the rules module for rules added in chat.
package rulematch

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/arnarg/bodi/internal/chat"
)

// Limits on a matcher.
const (
	MaxHosts    = 10
	MaxKeywords = 20
	MaxKeyword  = 60
	MaxRegex    = 200
)

// Attachment kinds a matcher can ask for.
const (
	AttachImage = "image"
	AttachVoice = "voice"
	AttachFile  = "file" // neither an image nor audio
	AttachAny   = "any"
)

// Spec is a matcher as configured or stored. Every field that is set must
// match; within a list, one item is enough. Who sent the message is
// checked by the caller (see Matcher.Match).
type Spec struct {
	LinkHosts  []string `json:"link_hosts,omitempty" yaml:"link_hosts"`
	Attachment string   `json:"attachment,omitempty" yaml:"attachment"`
	Keywords   []string `json:"keywords,omitempty" yaml:"keywords"`
	Regex      string   `json:"regex,omitempty" yaml:"regex"`
}

// Normalize validates s and returns it in canonical form: hosts lower
// case without scheme, "www.", port or path; keywords trimmed; duplicates
// dropped.
func (s Spec) Normalize() (Spec, error) {
	var out Spec
	for _, h := range s.LinkHosts {
		n, err := normalizeHost(h)
		if err != nil {
			return Spec{}, err
		}
		if !slices.Contains(out.LinkHosts, n) {
			out.LinkHosts = append(out.LinkHosts, n)
		}
	}
	if len(out.LinkHosts) > MaxHosts {
		return Spec{}, fmt.Errorf("at most %d link_hosts", MaxHosts)
	}
	switch a := strings.ToLower(strings.TrimSpace(s.Attachment)); a {
	case "", AttachImage, AttachVoice, AttachFile, AttachAny:
		out.Attachment = a
	default:
		return Spec{}, fmt.Errorf("attachment %q: want image, voice, file or any", s.Attachment)
	}
	for _, k := range s.Keywords {
		k = strings.Join(strings.Fields(k), " ")
		if len(Words(k)) == 0 {
			return Spec{}, fmt.Errorf("keyword %q has no letters or digits", k)
		}
		if len([]rune(k)) > MaxKeyword {
			return Spec{}, fmt.Errorf("keyword %q: at most %d characters", k, MaxKeyword)
		}
		if !slices.ContainsFunc(out.Keywords, func(o string) bool { return Fold(o) == Fold(k) }) {
			out.Keywords = append(out.Keywords, k)
		}
	}
	if len(out.Keywords) > MaxKeywords {
		return Spec{}, fmt.Errorf("at most %d keywords", MaxKeywords)
	}
	out.Regex = strings.TrimSpace(s.Regex)
	if len(out.Regex) > MaxRegex {
		return Spec{}, fmt.Errorf("regex: at most %d characters", MaxRegex)
	}
	if out.Regex != "" {
		if _, err := regexp.Compile(out.Regex); err != nil {
			return Spec{}, fmt.Errorf("regex: %w", err)
		}
	}
	if out.Empty() {
		return Spec{}, errors.New("a match needs at least one of link_hosts, attachment, keywords or regex")
	}
	return out, nil
}

// Empty reports whether s matches nothing in particular.
func (s Spec) Empty() bool {
	return len(s.LinkHosts) == 0 && s.Attachment == "" && len(s.Keywords) == 0 && s.Regex == ""
}

// hostRE is what a host may look like once normalized.
var hostRE = regexp.MustCompile(`^[\p{L}\p{N}-]+(\.[\p{L}\p{N}-]+)+$`)

func normalizeHost(h string) (string, error) {
	raw := h
	h = strings.ToLower(strings.TrimSpace(h))
	if i := strings.Index(h, "://"); i >= 0 {
		h = h[i+3:]
	}
	if i := strings.IndexAny(h, "/?#"); i >= 0 {
		h = h[:i]
	}
	if i := strings.LastIndexByte(h, ':'); i >= 0 {
		h = h[:i]
	}
	h = strings.TrimPrefix(h, "*.")
	h = strings.TrimPrefix(h, "www.")
	h = strings.TrimSuffix(h, ".")
	if !hostRE.MatchString(h) {
		return "", fmt.Errorf("link host %q: want a domain like instagram.com", raw)
	}
	return h, nil
}

// Matcher is a compiled Spec.
type Matcher struct {
	spec     Spec
	keywords [][]string // folded words of each keyword
	re       *regexp.Regexp
}

// Compile normalizes and compiles s.
func Compile(s Spec) (*Matcher, error) {
	s, err := s.Normalize()
	if err != nil {
		return nil, err
	}
	m := &Matcher{spec: s}
	for _, k := range s.Keywords {
		m.keywords = append(m.keywords, Words(k))
	}
	if s.Regex != "" {
		m.re = regexp.MustCompile(s.Regex) // checked by Normalize
	}
	return m, nil
}

// Spec is the normalized spec m was compiled from.
func (m *Matcher) Spec() Spec { return m.spec }

// Message is what a matcher looks at: the text, and the attachments with
// any voice transcripts.
type Message struct {
	Text        string
	Attachments []chat.Attachment
}

// Match reports whether msg matches. Who sent it is the caller's check.
func (m *Matcher) Match(msg Message) bool {
	if len(m.spec.LinkHosts) > 0 && !m.hasHost(msg.Text) {
		return false
	}
	if m.spec.Attachment != "" && !slices.ContainsFunc(msg.Attachments, m.attachmentMatches) {
		return false
	}
	texts := []string{msg.Text}
	for _, a := range msg.Attachments {
		if a.Transcript != "" {
			texts = append(texts, a.Transcript)
		}
	}
	if len(m.keywords) > 0 && !slices.ContainsFunc(texts, m.hasKeyword) {
		return false
	}
	if m.re != nil && !slices.ContainsFunc(texts, m.re.MatchString) {
		return false
	}
	return true
}

var linkRE = regexp.MustCompile(`(?i)\b(?:https?://|www\.)[^\s<>"'()\[\]]+`)

// Hosts lists the hosts of the links in text, lower case.
func Hosts(text string) []string {
	var out []string
	for _, l := range linkRE.FindAllString(text, -1) {
		if !strings.Contains(l, "://") {
			l = "http://" + l
		}
		u, err := url.Parse(l)
		if err != nil || u.Hostname() == "" {
			continue
		}
		out = append(out, strings.TrimSuffix(strings.ToLower(u.Hostname()), "."))
	}
	return out
}

func (m *Matcher) hasHost(text string) bool {
	for _, host := range Hosts(text) {
		for _, h := range m.spec.LinkHosts {
			if host == h || strings.HasSuffix(host, "."+h) {
				return true
			}
		}
	}
	return false
}

func (m *Matcher) attachmentMatches(a chat.Attachment) bool {
	switch m.spec.Attachment {
	case AttachImage:
		return a.IsImage()
	case AttachVoice:
		return a.AudioFormat() != ""
	case AttachFile:
		return !a.IsImage() && a.AudioFormat() == ""
	}
	return true // any
}

func (m *Matcher) hasKeyword(text string) bool {
	ws := Words(text)
	for _, k := range m.keywords {
		for i := 0; i+len(k) <= len(ws); i++ {
			if slices.Equal(ws[i:i+len(k)], k) {
				return true
			}
		}
	}
	return false
}

// Describe says in words which messages m matches, e.g. "links to
// instagram.com or instagr.am from Arnar". from is who must have sent
// them; "" means anyone.
func (m *Matcher) Describe(from string) string {
	var parts []string
	if hs := m.spec.LinkHosts; len(hs) > 0 {
		parts = append(parts, "links to "+orList(hs))
	}
	switch m.spec.Attachment {
	case AttachImage:
		parts = append(parts, "photos")
	case AttachVoice:
		parts = append(parts, "voice messages")
	case AttachFile:
		parts = append(parts, "files")
	case AttachAny:
		parts = append(parts, "attachments")
	}
	if len(m.spec.Keywords) > 0 {
		q := make([]string, len(m.spec.Keywords))
		for i, k := range m.spec.Keywords {
			q[i] = fmt.Sprintf("%q", k)
		}
		parts = append(parts, "the words "+orList(q))
	}
	if m.spec.Regex != "" {
		parts = append(parts, fmt.Sprintf("text matching /%s/", m.spec.Regex))
	}
	d := "messages with " + strings.Join(parts, " and ")
	if len(parts) == 1 && len(m.spec.Keywords) == 0 && m.spec.Regex == "" {
		d = parts[0] // "links to …", "photos"
	}
	if from == "" {
		return d + " from anyone"
	}
	return d + " from " + from
}

func orList(xs []string) string {
	switch len(xs) {
	case 0:
		return ""
	case 1:
		return xs[0]
	}
	return strings.Join(xs[:len(xs)-1], ", ") + " or " + xs[len(xs)-1]
}

var accents = strings.NewReplacer(
	"á", "a", "à", "a", "â", "a", "ä", "a", "ã", "a", "å", "a", "ā", "a",
	"é", "e", "è", "e", "ê", "e", "ë", "e", "ē", "e",
	"í", "i", "ì", "i", "î", "i", "ï", "i", "ī", "i",
	"ó", "o", "ò", "o", "ô", "o", "ö", "o", "õ", "o", "ø", "o", "ō", "o",
	"ú", "u", "ù", "u", "û", "u", "ü", "u", "ū", "u",
	"ý", "y", "ÿ", "y", "ç", "c", "ñ", "n",
	"ð", "d", "þ", "th", "æ", "ae", "œ", "oe", "ß", "ss",
)

// Fold lower-cases s and spells accented letters plainly, so "Bóði" and
// "BODI" both read "bodi".
func Fold(s string) string { return accents.Replace(strings.ToLower(s)) }

// Words splits folded s into words of letters and digits.
func Words(s string) []string {
	return strings.FieldsFunc(Fold(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}
