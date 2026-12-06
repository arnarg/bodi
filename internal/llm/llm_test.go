package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestUserImagesBecomeContentParts(t *testing.T) {
	msgs := toOpenAIMessages([]Message{
		{Role: RoleUser, Content: "plain"},
		{Role: RoleUser, Content: "Arnar: [sent a photo] what is this?", Images: []Image{{MIMEType: "image/png", Data: []byte("png")}}},
	})
	b, err := json.Marshal(msgs)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	for _, want := range []string{
		`{"content":"plain","role":"user"}`,
		`{"text":"Arnar: [sent a photo] what is this?","type":"text"}`,
		`{"image_url":{"url":"data:image/png;base64,cG5n"},"type":"image_url"}`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
}

func TestUserAudioBecomesInputAudioPart(t *testing.T) {
	b, err := json.Marshal(toOpenAIMessages([]Message{
		{Role: RoleUser, Content: "Transcribe this.", Audio: []Audio{{Format: "aac", Data: []byte("aac")}}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"input_audio":{"data":"YWFj","format":"aac"},"type":"input_audio"}`; !strings.Contains(string(b), want) {
		t.Errorf("missing %s in %s", want, b)
	}
}
