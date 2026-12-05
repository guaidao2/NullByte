package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOpenAITemperatureExplicitZeroIsSent(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	p := NewOpenAI(Config{BaseURL: srv.URL, Model: "m"}, srv.Client())
	if _, err := p.Chat(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "hi"}}, Temperature: 0, TemperatureSet: true,
	}); err != nil {
		t.Fatal(err)
	}
	value, ok := body["temperature"]
	if !ok {
		t.Fatal("explicit temperature 0 was omitted")
	}
	if value != float64(0) {
		t.Fatalf("temperature = %v, want 0", value)
	}
}

func TestOpenAITemperatureUnsetIsOmitted(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	p := NewOpenAI(Config{BaseURL: srv.URL, Model: "m"}, srv.Client())
	if _, err := p.Chat(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["temperature"]; ok {
		t.Fatalf("unset temperature was sent: %v", body["temperature"])
	}
}

func TestAnthropicTemperatureExplicitZeroIsSent(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`))
	}))
	defer srv.Close()
	p := NewAnthropic(Config{BaseURL: srv.URL, Model: "m"}, srv.Client())
	if _, err := p.Chat(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "hi"}}, Temperature: 0, TemperatureSet: true,
	}); err != nil {
		t.Fatal(err)
	}
	value, ok := body["temperature"]
	if !ok {
		t.Fatal("explicit temperature 0 was omitted")
	}
	if value != float64(0) {
		t.Fatalf("temperature = %v, want 0", value)
	}
}

func TestAnthropicTemperatureUnsetIsOmitted(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`))
	}))
	defer srv.Close()
	p := NewAnthropic(Config{BaseURL: srv.URL, Model: "m"}, srv.Client())
	if _, err := p.Chat(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["temperature"]; ok {
		t.Fatalf("unset temperature was sent: %v", body["temperature"])
	}
}
