package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

type testEnv struct {
	s       *Server
	profile *Profile
}

func newTestServer(t *testing.T, upstream *httptest.Server) *Server {
	t.Helper()
	cfg := &Config{
		APIKey:       "test-key",
		BaseURL:      upstream.URL,
		Referer:      "http://clachan.test",
		AppTitle:     "Clachan Test",
		DefaultModel: "test/model",
	}
	s := &Server{
		cfg:       cfg,
		log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		static:    os.DirFS("static"),
		store:     newTestStore(t),
		providers: newProviders(cfg),
		client:    upstream.Client(),
		limiter:   rate.NewLimiter(rate.Inf, 1),
		sem:       make(chan struct{}, maxStreams),
		hashSem:   make(chan struct{}, 2),
		logins:    newLoginLimiter(),
		started:   time.Now(),
	}
	s.models = newModelCache(upstream.Client(), s.log)
	return s
}

func newTestEnv(t *testing.T, upstream *httptest.Server) *testEnv {
	t.Helper()
	s := newTestServer(t, upstream)
	profile := createTestProfile(t, s.store, "Test User", true)
	return &testEnv{s: s, profile: profile}
}

func postChat(t *testing.T, s *Server, profile *Profile, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body))
	if profile != nil {
		req = req.WithContext(context.WithValue(req.Context(), profileContextKey{}, profile))
	}
	rec := httptest.NewRecorder()
	s.handleChat(rec, req)
	return rec
}

// donePayload returns the JSON payload of the terminal done event.
func donePayload(t *testing.T, body string) map[string]any {
	t.Helper()
	for _, frame := range strings.Split(body, "\n\n") {
		if !strings.Contains(frame, "event: done") {
			continue
		}
		for _, line := range strings.Split(frame, "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var payload map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &payload); err == nil {
				return payload
			}
		}
	}
	return nil
}

/* --------------------------------------------------------- responses mocks */

func emitEvent(w http.ResponseWriter, payload any) {
	data, _ := json.Marshal(payload)
	fmt.Fprintf(w, "data: %s\n\n", data)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func messageItem(text string) map[string]any {
	return map[string]any{
		"id":     "msg_1",
		"type":   "message",
		"role":   "assistant",
		"status": "completed",
		"content": []any{
			map[string]any{"type": "output_text", "text": text, "annotations": []any{}},
		},
	}
}

func completedEvent(output []any) map[string]any {
	return map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id":     "resp_1",
			"status": "completed",
			"model":  "test/model",
			"output": output,
			"usage": map[string]any{
				"input_tokens":  3,
				"output_tokens": 3,
				"total_tokens":  6,
			},
		},
	}
}

func emitTextResponse(w http.ResponseWriter, text string, chunks []string) {
	w.Header().Set("Content-Type", "text/event-stream")
	emitEvent(w, map[string]any{
		"type":         "response.output_item.added",
		"output_index": 0,
		"item": map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "status": "in_progress", "content": []any{},
		},
	})
	for _, chunk := range chunks {
		emitEvent(w, map[string]any{
			"type": "response.output_text.delta", "output_index": 0, "content_index": 0, "delta": chunk,
		})
	}
	item := messageItem(text)
	emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item})
	emitEvent(w, completedEvent([]any{item}))
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func TestChatStreamsAndPersists(t *testing.T) {
	var gotAuth, gotReferer, gotPath, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotReferer = r.Header.Get("HTTP-Referer")
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)

		fmt.Fprint(w, ": OPENROUTER PROCESSING\n\n")
		emitTextResponse(w, "Hello, world", []string{"Hello", ", ", "world"})
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	conv, err := env.s.store.createConversation(context.Background(), env.profile.ID, providerOpenRouter, "test/model", "be terse", "price", "", true, true, defaultToolCalls, "")
	if err != nil {
		t.Fatalf("createConversation: %v", err)
	}

	body := fmt.Sprintf(`{"conversationId":%q,"provider":"openrouter","model":"test/model","content":"  say hello  "}`, conv.ID)
	rec := postChat(t, env.s, env.profile, body)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type = %q", ct)
	}
	if gotPath != "/responses" {
		t.Fatalf("upstream path = %q, want /responses", gotPath)
	}
	if gotAuth != "Bearer test-key" {
		t.Fatalf("authorization = %q", gotAuth)
	}
	if gotReferer != "http://clachan.test" {
		t.Fatalf("HTTP-Referer = %q", gotReferer)
	}
	for _, want := range []string{
		`"stream":true`,
		`"instructions":"be terse"`,
		`"role":"user"`,
		`"content":"say hello"`,
	} {
		if !strings.Contains(gotBody, want) {
			t.Fatalf("upstream body missing %q: %s", want, gotBody)
		}
	}
	if strings.Contains(gotBody, `"role":"system"`) {
		t.Fatalf("system prompt must be sent as instructions: %s", gotBody)
	}
	if !strings.Contains(gotBody, `"provider":{"sort":"price"}`) {
		t.Fatalf("upstream body missing provider sort: %s", gotBody)
	}

	out := rec.Body.String()
	for _, want := range []string{"event: meta", "event: delta", "event: done", `"text":"Hello"`, `"saved":true`} {
		if !strings.Contains(out, want) {
			t.Fatalf("response missing %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "event: meta") > strings.Index(out, "event: delta") {
		t.Fatalf("meta must precede deltas:\n%s", out)
	}

	saved, err := env.s.store.getConversation(context.Background(), env.profile.ID, conv.ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	if len(saved.Messages) != 2 {
		t.Fatalf("messages = %d, want 2: %+v", len(saved.Messages), saved.Messages)
	}
	if saved.Messages[0].Content != "say hello" {
		t.Fatalf("user content = %q", saved.Messages[0].Content)
	}
	if saved.Messages[1].Role != "assistant" || saved.Messages[1].Content != "Hello, world" {
		t.Fatalf("assistant = %+v", saved.Messages[1])
	}
	if saved.Title != "say hello" {
		t.Fatalf("title = %q", saved.Title)
	}
}

func TestChatSendsAndPersistsAttachments(t *testing.T) {
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		emitTextResponse(w, "seen", []string{"seen"})
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	conv, err := env.s.store.createConversation(context.Background(), env.profile.ID, providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	if err != nil {
		t.Fatalf("createConversation: %v", err)
	}

	image := Attachment{
		Kind: "image",
		Name: "photo.jpg",
		MIME: "image/jpeg",
		Data: testDataURL("image/jpeg", []byte("image bytes")),
	}
	pdf := Attachment{
		Kind: "pdf",
		Name: "report.pdf",
		MIME: "application/pdf",
		Data: testDataURL("application/pdf", []byte("%PDF-1.4")),
	}
	body, _ := json.Marshal(map[string]any{
		"conversationId": conv.ID,
		"model":          "test/model",
		"content":        "what is this?",
		"attachments":    []Attachment{image, pdf},
	})

	rec := postChat(t, env.s, env.profile, string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	for _, want := range []string{
		`"type":"input_image"`,
		`"image_url":"` + image.Data + `"`,
		`"type":"input_file"`,
		`"filename":"report.pdf"`,
		`"file_data":"` + pdf.Data + `"`,
	} {
		if !strings.Contains(gotBody, want) {
			t.Fatalf("upstream body missing %q:\n%s", want, gotBody)
		}
	}
	if strings.Contains(gotBody, `"plugins"`) {
		t.Fatalf("Responses request must not use the Chat Completions file-parser plugin: %s", gotBody)
	}

	saved, err := env.s.store.getConversation(context.Background(), env.profile.ID, conv.ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	if len(saved.Messages) != 2 {
		t.Fatalf("messages = %+v", saved.Messages)
	}
	if len(saved.Messages[0].Attachments) != 2 ||
		saved.Messages[0].Attachments[0].Name != "photo.jpg" ||
		saved.Messages[0].Attachments[1].Name != "report.pdf" {
		t.Fatalf("persisted attachments = %+v", saved.Messages[0].Attachments)
	}
}

func TestChatSendsServerToolsAndCapturesCitations(t *testing.T) {
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)

		w.Header().Set("Content-Type", "text/event-stream")
		reasoning := map[string]any{
			"id":      "rs_1",
			"type":    "reasoning",
			"status":  "completed",
			"summary": []any{map[string]any{"type": "summary_text", "text": "Need a search."}},
		}
		search := map[string]any{
			"id":     "ws_1",
			"type":   "openrouter:web_search",
			"status": "completed",
			"action": map[string]any{
				"type":    "search",
				"query":   "example",
				"sources": []any{map[string]any{"type": "url", "url": "https://example.com/a"}},
			},
		}
		message := messageItem("Search answer")

		emitEvent(w, map[string]any{
			"type":         "response.output_item.added",
			"output_index": 0,
			"item":         map[string]any{"id": "rs_1", "type": "reasoning", "status": "in_progress", "summary": []any{}},
		})
		emitEvent(w, map[string]any{"type": "response.reasoning_summary_text.delta", "output_index": 0, "summary_index": 0, "delta": "Need "})
		emitEvent(w, map[string]any{"type": "response.reasoning_summary_text.delta", "output_index": 0, "summary_index": 0, "delta": "a search."})
		emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": reasoning})
		emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 1, "item": search})
		emitEvent(w, map[string]any{
			"type": "response.output_text.annotation.added",
			"annotation": map[string]any{
				"type":         "url_citation",
				"url_citation": map[string]any{"url": "https://example.com/a", "title": "Example result", "content": "An excerpt."},
			},
		})
		emitEvent(w, map[string]any{"type": "response.output_text.delta", "output_index": 2, "content_index": 0, "delta": "Search answer"})
		emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 2, "item": message})
		completed := completedEvent([]any{reasoning, search, message})
		completed["response"].(map[string]any)["usage"] = map[string]any{
			"input_tokens": 10, "output_tokens": 5, "total_tokens": 15,
			"server_tool_use_details": map[string]any{
				"tool_calls_executed": 2, "tool_calls_requested": 2, "web_search_requests": 1,
			},
		}
		emitEvent(w, completed)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	conv, err := env.s.store.createConversation(context.Background(), env.profile.ID,
		providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	if err != nil {
		t.Fatalf("createConversation: %v", err)
	}

	body := fmt.Sprintf(`{"conversationId":%q,"content":"search","toolsEnabled":true,"maxToolCalls":7,"timezone":"Europe/London"}`, conv.ID)
	rec := postChat(t, env.s, env.profile, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	for _, want := range []string{
		`"openrouter:datetime"`,
		`"openrouter:web_search"`,
		`"openrouter:web_fetch"`,
		`"openrouter:experimental__search_models"`,
		`"max_tool_calls":7`,
		`"max_uses":7`,
	} {
		if !strings.Contains(gotBody, want) {
			t.Fatalf("upstream body missing %q:\n%s", want, gotBody)
		}
	}

	out := rec.Body.String()
	for _, want := range []string{"event: reasoning", "event: step", "event: citation", "Example result", `"toolRun"`, `"steps"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("response missing %q:\n%s", want, out)
		}
	}

	saved, err := env.s.store.getConversation(context.Background(), env.profile.ID, conv.ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	if len(saved.Messages) != 2 {
		t.Fatalf("messages = %d", len(saved.Messages))
	}
	reply := saved.Messages[1]
	if len(reply.Citations) != 1 || reply.Citations[0].URL != "https://example.com/a" ||
		reply.Citations[0].Excerpt != "An excerpt." {
		t.Fatalf("citations = %+v", reply.Citations)
	}
	if len(reply.Steps) != 1 {
		t.Fatalf("steps = %+v", reply.Steps)
	}
	step := reply.Steps[0]
	if step.Tool != "web_search" || step.Query != "example" || step.Reasoning != "Need a search." {
		t.Fatalf("step = %+v", step)
	}
	if len(step.Sources) != 1 || step.Sources[0].Title != "Example result" {
		t.Fatalf("step sources = %+v", step.Sources)
	}
	if reply.ToolRun == nil || reply.ToolRun.Calls != 2 || reply.ToolRun.Searches != 1 ||
		len(reply.ToolRun.Activities) != 1 || reply.ToolRun.Activities[0].Name != "web_search" {
		t.Fatalf("tool run = %+v", reply.ToolRun)
	}
}

func TestChatSendsReasoningEffort(t *testing.T) {
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		emitTextResponse(w, "ok", []string{"ok"})
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	provider, err := env.s.providerFor(context.Background(), env.profile.ID, providerOpenRouter)
	if err != nil {
		t.Fatalf("providerFor: %v", err)
	}
	env.s.models.models = map[string][]Model{
		provider.cacheKey(): {{
			ID:                "test/model",
			SupportsReasoning: true,
			Reasoning: &ReasoningInfo{
				SupportedEfforts: []string{"high", "medium", "low"},
				DefaultEffort:    "medium",
				DefaultEnabled:   true,
			},
		}},
	}
	conv, err := env.s.store.createConversation(context.Background(), env.profile.ID,
		providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	if err != nil {
		t.Fatalf("createConversation: %v", err)
	}

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(
		`{"conversationId":%q,"content":"think","reasoningEffort":"low"}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(gotBody, `"reasoning":{"effort":"low","summary":"auto"}`) {
		t.Fatalf("upstream body missing reasoning: %s", gotBody)
	}

	saved, err := env.s.store.getConversation(context.Background(), env.profile.ID, conv.ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	if saved.ReasoningEffort != "low" {
		t.Fatalf("saved effort = %q", saved.ReasoningEffort)
	}
}

func TestChatRunsTavilyFunctionRound(t *testing.T) {
	var requests int
	var bodies []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		requests++
		w.Header().Set("Content-Type", "text/event-stream")
		if requests == 1 {
			reasoning := map[string]any{
				"id": "rs_1", "type": "reasoning", "status": "completed",
				"summary": []any{map[string]any{"type": "summary_text", "text": "Need a search."}},
			}
			call := map[string]any{
				"id":        "fc_1",
				"type":      "function_call",
				"call_id":   "call_1",
				"name":      tavilySearchFunction,
				"arguments": `{"query":"latest Go release"}`,
				"status":    "completed",
			}
			emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": reasoning})
			emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 1, "item": call})
			// Reasoning is deliberately absent here: some upstreams omit it
			// from the terminal output, so its indexes shift down by one.
			emitEvent(w, completedEvent([]any{call}))
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		emitTextResponse(w, "Tavily answer", []string{"Tavily answer"})
	}))
	defer upstream.Close()

	var tavilyCalls int
	tavily := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tavilyCalls++
		if r.URL.Path != "/search" {
			t.Errorf("Tavily path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tvly-live-key" {
			t.Errorf("Tavily auth = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"query":"latest Go release","results":[
			{"title":"Go release notes","url":"https://go.dev/doc/devel/release","content":"The latest release notes.","score":0.9}]}`)
	}))
	defer tavily.Close()

	env := newTestEnv(t, upstream)
	env.s.cfg.TavilyBaseURL = tavily.URL
	box, err := newSecretBox([]byte("clachan-test-secret-key-0123456789"))
	if err != nil {
		t.Fatalf("newSecretBox: %v", err)
	}
	env.s.secrets = box
	sealed, err := box.seal("tvly-live-key")
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	ctx := context.Background()
	if err := env.s.store.updateProfileTavilyKey(ctx, env.profile.ID, sealed); err != nil {
		t.Fatalf("save Tavily key: %v", err)
	}
	conv, err := env.s.store.createConversation(ctx, env.profile.ID,
		providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	if err != nil {
		t.Fatalf("createConversation: %v", err)
	}

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(
		`{"conversationId":%q,"content":"what is new","webProvider":"tavily","toolsEnabled":true}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if requests != 2 {
		t.Fatalf("upstream requests = %d, want 2", requests)
	}
	if tavilyCalls != 1 {
		t.Fatalf("Tavily calls = %d, want 1", tavilyCalls)
	}
	if !strings.Contains(bodies[0], `"function","name":"tavily_search"`) {
		t.Fatalf("first request missing Tavily function tool: %s", bodies[0])
	}
	for _, want := range []string{`"type":"function_call_output"`, `"call_id":"call_1"`, `"type":"reasoning"`, "Need a search.", "Go release notes"} {
		if !strings.Contains(bodies[1], want) {
			t.Fatalf("second request missing %q: %s", want, bodies[1])
		}
	}

	out := rec.Body.String()
	for _, want := range []string{"event: step", `"provider":"tavily"`, "Tavily answer", `"citations"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("response missing %q:\n%s", want, out)
		}
	}

	saved, err := env.s.store.getConversation(ctx, env.profile.ID, conv.ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	if saved.WebProvider != webProviderTavily {
		t.Fatalf("conversation web provider = %q", saved.WebProvider)
	}
	reply := saved.Messages[len(saved.Messages)-1]
	if len(reply.Steps) != 1 || reply.Steps[0].Tool != "web_search" ||
		reply.Steps[0].Provider != webProviderTavily {
		t.Fatalf("steps = %+v", reply.Steps)
	}
	if len(reply.Citations) != 1 || reply.Citations[0].Title != "Go release notes" {
		t.Fatalf("citations = %+v", reply.Citations)
	}
}

func TestChatTavilyReasoningPartDoesNotLeakIntoAnswer(t *testing.T) {
	var requests int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		requests++
		w.Header().Set("Content-Type", "text/event-stream")
		if requests == 1 {
			reasoning := map[string]any{
				"id": "rs_1", "type": "reasoning", "status": "completed",
				"content": []any{map[string]any{"type": "reasoning_text", "text": "SECRET-THINKING"}},
			}
			call := map[string]any{
				"id": "fc_1", "type": "function_call", "call_id": "call_1",
				"name": tavilySearchFunction, "arguments": `{"query":"latest Go release"}`,
				"status": "completed",
			}
			emitEvent(w, map[string]any{"type": "response.output_item.added", "output_index": 0,
				"item": map[string]any{"id": "rs_1", "type": "reasoning", "status": "in_progress", "summary": []any{}}})
			emitEvent(w, map[string]any{"type": "response.reasoning_text.delta", "output_index": 0,
				"item_id": "rs_1", "delta": "SECRET-THINKING"})
			// Some upstreams report a reasoning content part through the same
			// event as answer text. It must not become the visible reply.
			emitEvent(w, map[string]any{"type": "response.content_part.done", "output_index": 0,
				"part": map[string]any{"type": "reasoning_text", "text": "SECRET-THINKING"}})
			emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": reasoning})
			emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 1, "item": call})
			emitEvent(w, completedEvent([]any{reasoning, call}))
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		emitTextResponse(w, "Tavily answer", []string{"Tavily answer"})
	}))
	defer upstream.Close()

	tavily := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"query":"latest Go release","results":[
			{"title":"Go release notes","url":"https://go.dev/doc/devel/release","content":"notes","score":0.9}]}`)
	}))
	defer tavily.Close()

	env := newTestEnv(t, upstream)
	env.s.cfg.TavilyBaseURL = tavily.URL
	box, err := newSecretBox([]byte("clachan-test-secret-key-0123456789"))
	if err != nil {
		t.Fatalf("newSecretBox: %v", err)
	}
	env.s.secrets = box
	sealed, err := box.seal("tvly-live-key")
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	ctx := context.Background()
	if err := env.s.store.updateProfileTavilyKey(ctx, env.profile.ID, sealed); err != nil {
		t.Fatalf("save Tavily key: %v", err)
	}
	conv, err := env.s.store.createConversation(ctx, env.profile.ID,
		providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	if err != nil {
		t.Fatalf("createConversation: %v", err)
	}

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(
		`{"conversationId":%q,"content":"what is new","webProvider":"tavily","toolsEnabled":true}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	done := donePayload(t, rec.Body.String())
	if done == nil {
		t.Fatalf("no done event: %s", rec.Body.String())
	}
	content, _ := done["content"].(string)
	if content != "Tavily answer" {
		t.Fatalf("done content = %q, want only the answer", content)
	}
	steps, _ := done["steps"].([]any)
	if len(steps) != 1 {
		t.Fatalf("steps = %#v", done["steps"])
	}
	step, _ := steps[0].(map[string]any)
	if reasoning, _ := step["reasoning"].(string); !strings.Contains(reasoning, "SECRET-THINKING") {
		t.Fatalf("step reasoning = %q", reasoning)
	}

	saved, err := env.s.store.getConversation(ctx, env.profile.ID, conv.ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	reply := saved.Messages[len(saved.Messages)-1]
	if reply.Content != "Tavily answer" {
		t.Fatalf("saved content = %q", reply.Content)
	}
}

func TestChatRoutesReasoningStreamedOnAnswerChannel(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		reasoning := map[string]any{
			"id": "rs_1", "type": "reasoning", "status": "completed",
			"content": []any{map[string]any{"type": "reasoning_text", "text": "SECRET-STREAM"}},
		}
		message := messageItem("Real answer")
		emitEvent(w, map[string]any{"type": "response.output_item.added", "output_index": 0,
			"item": map[string]any{"id": "rs_1", "type": "reasoning", "status": "in_progress", "summary": []any{}}})
		// Some upstreams stream reasoning on the answer channel, but keep the
		// reasoning item id. Route it back to the reasoning block.
		emitEvent(w, map[string]any{"type": "response.output_text.delta", "output_index": 0,
			"item_id": "rs_1", "delta": "SECRET-STREAM"})
		emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": reasoning})
		emitEvent(w, map[string]any{"type": "response.output_item.added", "output_index": 1,
			"item": map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}}})
		emitEvent(w, map[string]any{"type": "response.output_text.delta", "output_index": 1,
			"item_id": "msg_1", "delta": "Real answer"})
		emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 1, "item": message})
		emitEvent(w, completedEvent([]any{reasoning, message}))
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	conv, err := env.s.store.createConversation(context.Background(), env.profile.ID,
		providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	if err != nil {
		t.Fatalf("createConversation: %v", err)
	}
	rec := postChat(t, env.s, env.profile, fmt.Sprintf(
		`{"conversationId":%q,"content":"think","toolsEnabled":true}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	done := donePayload(t, rec.Body.String())
	if done == nil {
		t.Fatalf("no done event: %s", rec.Body.String())
	}
	if content, _ := done["content"].(string); content != "Real answer" {
		t.Fatalf("done content = %q", content)
	}
	out := rec.Body.String()
	if !strings.Contains(out, "event: reasoning") || !strings.Contains(out, "SECRET-STREAM") {
		t.Fatalf("reasoning missing from reasoning event:\n%s", out)
	}
	for _, frame := range strings.Split(out, "\n\n") {
		if strings.Contains(frame, "SECRET-STREAM") && strings.Contains(frame, "event: delta") {
			t.Fatalf("reasoning streamed as answer delta:\n%s", frame)
		}
	}
}

func TestChatFallsBackToOpenRouterAfterTavilyFailure(t *testing.T) {
	var requests int
	var bodies []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		requests++
		w.Header().Set("Content-Type", "text/event-stream")
		if requests == 1 {
			reasoning := map[string]any{
				"id": "rs_1", "type": "reasoning", "status": "completed",
				"summary": []any{map[string]any{"type": "summary_text", "text": "Need a search."}},
			}
			call := map[string]any{
				"id":        "fc_1",
				"type":      "function_call",
				"call_id":   "call_1",
				"name":      tavilySearchFunction,
				"arguments": `{"query":"latest Go release"}`,
				"status":    "completed",
			}
			emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": reasoning})
			emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 1, "item": call})
			// Reasoning is deliberately absent here: some upstreams omit it
			// from the terminal output, so its indexes shift down by one.
			emitEvent(w, completedEvent([]any{call}))
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		emitTextResponse(w, "OpenRouter fallback answer", []string{"OpenRouter fallback answer"})
	}))
	defer upstream.Close()

	tavily := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, `{"detail":{"error":"upstream unavailable"}}`)
	}))
	defer tavily.Close()

	env := newTestEnv(t, upstream)
	env.s.cfg.TavilyBaseURL = tavily.URL
	box, _ := newSecretBox([]byte("clachan-test-secret-key-0123456789"))
	env.s.secrets = box
	sealed, _ := box.seal("tvly-live-key")
	ctx := context.Background()
	if err := env.s.store.updateProfileTavilyKey(ctx, env.profile.ID, sealed); err != nil {
		t.Fatalf("save Tavily key: %v", err)
	}
	conv, _ := env.s.store.createConversation(ctx, env.profile.ID,
		providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(
		`{"conversationId":%q,"content":"what is new","webProvider":"tavily","toolsEnabled":true}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if requests != 2 {
		t.Fatalf("upstream requests = %d, want 2", requests)
	}
	for _, want := range []string{`"openrouter:web_search"`, `"openrouter:web_fetch"`, "Tavily search failed"} {
		if !strings.Contains(bodies[1], want) {
			t.Fatalf("fallback request missing %q: %s", want, bodies[1])
		}
	}
	if !strings.Contains(rec.Body.String(), "OpenRouter fallback answer") {
		t.Fatalf("response missing answer:\n%s", rec.Body.String())
	}
}

func TestChatRejectsUnknownReasoningEffort(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream must not be called for an unknown effort")
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	conv, _ := env.s.store.createConversation(context.Background(), env.profile.ID,
		providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(
		`{"conversationId":%q,"content":"think","reasoningEffort":"turbo"}`, conv.ID))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestChatWebToolsCanBeDisabled(t *testing.T) {
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		emitTextResponse(w, "ok", []string{"ok"})
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	conv, _ := env.s.store.createConversation(context.Background(), env.profile.ID,
		providerOpenRouter, "test/model", "", "", "", true, false, 4, "")

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(`{"conversationId":%q,"content":"hi"}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(gotBody, "openrouter:web_search") || strings.Contains(gotBody, "openrouter:web_fetch") {
		t.Fatalf("web tools present while disabled:\n%s", gotBody)
	}
	if !strings.Contains(gotBody, `"openrouter:datetime"`) || !strings.Contains(gotBody, `"max_tool_calls":4`) {
		t.Fatalf("always-on tools missing:\n%s", gotBody)
	}
}

func TestChatUpstreamRateLimitDoesNotPersist(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"slow down","code":429}}`)
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	conv, _ := env.s.store.createConversation(context.Background(), env.profile.ID, providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(`{"conversationId":%q,"content":"hi"}`, conv.ID))

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got != "3" {
		t.Fatalf("Retry-After = %q, want 3", got)
	}
	if !strings.Contains(rec.Body.String(), `"rate_limited"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}

	// Nothing may be persisted: the retry would duplicate the user turn.
	saved, _ := env.s.store.getConversation(context.Background(), env.profile.ID, conv.ID)
	if len(saved.Messages) != 0 {
		t.Fatalf("messages after 429 = %+v", saved.Messages)
	}
}

func TestChatBusyReturns503(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream must not be called while saturated")
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	env.s.sem <- struct{}{}
	env.s.sem <- struct{}{}

	rec := postChat(t, env.s, env.profile, `{"conversationId":"anything","content":"hi"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"busy"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestChatRegenerateReplacesReply(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		emitTextResponse(w, "fresh reply", []string{"fresh reply"})
	}))
	defer upstream.Close()

	ctx := context.Background()
	env := newTestEnv(t, upstream)
	conv, _ := env.s.store.createConversation(ctx, env.profile.ID, providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	if _, _, err := env.s.store.appendUserMessage(ctx, env.profile.ID, conv.ID, providerOpenRouter, "test/model", "question", nil); err != nil {
		t.Fatalf("append user: %v", err)
	}
	oldID := newID()
	if err := env.s.store.saveAssistant(ctx, env.profile.ID, conv.ID, oldID, "stale reply", "", nil, nil, nil, false); err != nil {
		t.Fatalf("save assistant: %v", err)
	}

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(`{"conversationId":%q,"action":"regenerate"}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	saved, _ := env.s.store.getConversation(ctx, env.profile.ID, conv.ID)
	if len(saved.Messages) != 2 {
		t.Fatalf("messages = %+v", saved.Messages)
	}
	if saved.Messages[1].ID != oldID {
		t.Fatalf("assistant id changed: %q != %q", saved.Messages[1].ID, oldID)
	}
	if saved.Messages[1].Content != "fresh reply" {
		t.Fatalf("assistant content = %q", saved.Messages[1].Content)
	}
}

func TestChatRegenerateRejectsStaleMessageID(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream must not be called for a stale regenerate")
	}))
	defer upstream.Close()

	ctx := context.Background()
	env := newTestEnv(t, upstream)
	conv, _ := env.s.store.createConversation(ctx, env.profile.ID, providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	if _, _, err := env.s.store.appendUserMessage(ctx, env.profile.ID, conv.ID, providerOpenRouter, "test/model", "question", nil); err != nil {
		t.Fatalf("append user: %v", err)
	}
	replyID := newID()
	if err := env.s.store.saveAssistant(ctx, env.profile.ID, conv.ID, replyID, "latest reply", "", nil, nil, nil, false); err != nil {
		t.Fatalf("save assistant: %v", err)
	}

	// Another tab appended a turn after this client rendered the reply.
	rec := postChat(t, env.s, env.profile, fmt.Sprintf(
		`{"conversationId":%q,"action":"regenerate","messageId":%q}`, conv.ID, "some-older-reply"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	saved, _ := env.s.store.getConversation(ctx, env.profile.ID, conv.ID)
	if len(saved.Messages) != 2 || saved.Messages[1].ID != replyID || saved.Messages[1].Content != "latest reply" {
		t.Fatalf("messages changed: %+v", saved.Messages)
	}
}

func TestChatDetectsTruncatedUpstreamStream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		emitEvent(w, map[string]any{
			"type": "response.output_text.delta", "output_index": 0, "content_index": 0, "delta": "partial answer",
		})
		// Return without [DONE] or response.completed: the stream was cut short.
	}))
	defer upstream.Close()

	ctx := context.Background()
	env := newTestEnv(t, upstream)
	conv, _ := env.s.store.createConversation(ctx, env.profile.ID, providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(`{"conversationId":%q,"content":"hello"}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, "closed before the reply finished") {
		t.Fatalf("expected an incomplete-stream error, body = %s", body)
	}
	if strings.Contains(body, "event: done") {
		t.Fatalf("truncated stream must not report done, body = %s", body)
	}

	// The partial text is still persisted so it is not lost.
	saved, _ := env.s.store.getConversation(ctx, env.profile.ID, conv.ID)
	if len(saved.Messages) != 2 || saved.Messages[1].Content != "partial answer" {
		t.Fatalf("saved messages = %+v", saved.Messages)
	}
}

// A buffered upstream can deliver the answer only in terminal events, with no
// incremental deltas. That reply must not be treated as empty.
func TestChatRecoversTextFromTerminalEvents(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		emitEvent(w, map[string]any{
			"type":         "response.output_item.added",
			"output_index": 0,
			"item": map[string]any{
				"id": "msg_1", "type": "message", "role": "assistant", "status": "in_progress", "content": []any{},
			},
		})
		emitEvent(w, map[string]any{
			"type": "response.content_part.done", "output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": `{"ok":true}`},
		})
		emitEvent(w, map[string]any{
			"type": "response.output_text.done", "output_index": 0, "content_index": 0, "text": `{"ok":true}`,
		})
		item := messageItem(`{"ok":true}`)
		emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item})
		emitEvent(w, completedEvent([]any{item}))
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	ctx := context.Background()
	env := newTestEnv(t, upstream)
	conv, _ := env.s.store.createConversation(ctx, env.profile.ID, providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(`{"conversationId":%q,"content":"parse this"}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "event: done") || !strings.Contains(body, `"saved":true`) {
		t.Fatalf("expected a saved done event, body = %s", body)
	}
	if !strings.Contains(body, `\"ok\":true`) {
		t.Fatalf("done event lost the reply text, body = %s", body)
	}

	saved, _ := env.s.store.getConversation(ctx, env.profile.ID, conv.ID)
	if len(saved.Messages) != 2 || saved.Messages[1].Content != `{"ok":true}` {
		t.Fatalf("saved messages = %+v", saved.Messages)
	}
}

// Some Responses implementations put the answer in a top-level output_text
// field and leave output empty.
func TestChatRecoversTopLevelOutputText(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		completed := completedEvent(nil)
		completed["response"].(map[string]any)["output_text"] = "finished in the completed event"
		emitEvent(w, completed)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	ctx := context.Background()
	env := newTestEnv(t, upstream)
	conv, _ := env.s.store.createConversation(ctx, env.profile.ID, providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(`{"conversationId":%q,"content":"hello"}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "finished in the completed event") || !strings.Contains(body, `"saved":true`) {
		t.Fatalf("top-level output_text was lost, body = %s", body)
	}
}

// A reasoning-only reply used to be deleted with an "empty reply" toast even
// though the provider had generated (and logged) content.
func TestChatKeepsReasoningOnlyReply(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		reasoning := map[string]any{
			"id":     "rs_1",
			"type":   "reasoning",
			"status": "completed",
			"summary": []any{
				map[string]any{"type": "summary_text", "text": "Only thinking."},
			},
		}
		emitEvent(w, map[string]any{
			"type":         "response.output_item.added",
			"output_index": 0,
			"item":         map[string]any{"id": "rs_1", "type": "reasoning", "status": "in_progress", "summary": []any{}},
		})
		emitEvent(w, map[string]any{
			"type": "response.reasoning_summary_text.delta", "output_index": 0, "summary_index": 0, "delta": "Only thinking.",
		})
		emitEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": reasoning})
		completed := completedEvent([]any{reasoning})
		completed["response"].(map[string]any)["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
		emitEvent(w, completed)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	ctx := context.Background()
	env := newTestEnv(t, upstream)
	conv, _ := env.s.store.createConversation(ctx, env.profile.ID, providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(`{"conversationId":%q,"content":"think hard"}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "event: done") || !strings.Contains(body, `"saved":true`) {
		t.Fatalf("reasoning-only reply must still complete and save, body = %s", body)
	}
	if !strings.Contains(body, `"reasoning":"Only thinking."`) || !strings.Contains(body, `"finishReason":"max_output_tokens"`) {
		t.Fatalf("done event lost the reasoning or finish reason, body = %s", body)
	}
	if strings.Contains(body, `"content":`) {
		t.Fatalf("reasoning-only reply must not invent content, body = %s", body)
	}

	saved, _ := env.s.store.getConversation(ctx, env.profile.ID, conv.ID)
	if len(saved.Messages) != 2 || saved.Messages[1].Content != "" || saved.Messages[1].Reasoning != "Only thinking." {
		t.Fatalf("saved messages = %+v", saved.Messages)
	}
}

func TestChatEditTruncatesAndResends(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		emitTextResponse(w, "answer to edited", []string{"answer to edited"})
	}))
	defer upstream.Close()

	ctx := context.Background()
	env := newTestEnv(t, upstream)
	conv, _ := env.s.store.createConversation(ctx, env.profile.ID, providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	first, _, _ := env.s.store.appendUserMessage(ctx, env.profile.ID, conv.ID, providerOpenRouter, "test/model", "original", nil)
	_, _, _ = env.s.store.appendUserMessage(ctx, env.profile.ID, conv.ID, providerOpenRouter, "test/model", "follow up", nil)
	_ = env.s.store.saveAssistant(ctx, env.profile.ID, conv.ID, newID(), "old answer", "", nil, nil, nil, false)

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(
		`{"conversationId":%q,"action":"edit","messageId":%q,"content":"edited"}`, conv.ID, first.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	saved, _ := env.s.store.getConversation(ctx, env.profile.ID, conv.ID)
	if len(saved.Messages) != 2 {
		t.Fatalf("messages = %+v", saved.Messages)
	}
	if saved.Messages[0].ID != first.ID || saved.Messages[0].Content != "edited" {
		t.Fatalf("edited message = %+v", saved.Messages[0])
	}
	if saved.Messages[1].Content != "answer to edited" {
		t.Fatalf("assistant = %+v", saved.Messages[1])
	}
}

func TestChatRequiresProfile(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream must not be called without a profile")
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	rec := postChat(t, env.s, nil, `{"conversationId":"x","content":"hi"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestChatRejectsAnotherProfilesConversation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream must not be called for a foreign conversation")
	}))
	defer upstream.Close()

	ctx := context.Background()
	env := newTestEnv(t, upstream)
	conv, _ := env.s.store.createConversation(ctx, env.profile.ID, providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	other := createTestProfile(t, env.s.store, "Other", false)

	rec := postChat(t, env.s, other, fmt.Sprintf(`{"conversationId":%q,"content":"steal"}`, conv.ID))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestChatSpecificProviderRouting(t *testing.T) {
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		emitTextResponse(w, "ok", []string{"ok"})
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	conv, err := env.s.store.createConversation(context.Background(), env.profile.ID,
		providerOpenRouter, "test/model", "", "", "deepinfra/turbo", false, true, defaultToolCalls, "")
	if err != nil {
		t.Fatalf("createConversation: %v", err)
	}

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(`{"conversationId":%q,"content":"route"}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(gotBody, `"provider":{"only":["deepinfra/turbo"],"allow_fallbacks":false}`) {
		t.Fatalf("upstream body missing provider only: %s", gotBody)
	}
}

func TestChatNoDataRetention(t *testing.T) {
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		emitTextResponse(w, "ok", []string{"ok"})
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	env.profile.NoDataRetention = true
	conv, err := env.s.store.createConversation(context.Background(), env.profile.ID,
		providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	if err != nil {
		t.Fatalf("createConversation: %v", err)
	}

	rec := postChat(t, env.s, env.profile, fmt.Sprintf(`{"conversationId":%q,"content":"private"}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(gotBody, `"provider":{"data_collection":"deny"}`) {
		t.Fatalf("upstream body missing data_collection: %s", gotBody)
	}
}

func TestBuildSystemPrompt(t *testing.T) {
	got := buildSystemPrompt("Be precise.", "Clachan", "Ada", "Works on embedded systems.")
	want := "Your name is Clachan.\n\nBe precise.\n\n## About the user\nThe user's name is Ada.\nWorks on embedded systems."
	if got != want {
		t.Fatalf("buildSystemPrompt = %q, want %q", got, want)
	}

	// Do not duplicate a name already present in the instructions.
	got = buildSystemPrompt("You are Clachan, a precise assistant.", "Clachan", "", "")
	if got != "You are Clachan, a precise assistant." {
		t.Fatalf("duplicate name = %q", got)
	}
	if got := buildSystemPrompt("", "", "", "Prefers short answers."); got != "## About the user\nPrefers short answers." {
		t.Fatalf("user-only prompt = %q", got)
	}
	if got := buildSystemPrompt("", "", "", ""); got != "" {
		t.Fatalf("empty prompt = %q", got)
	}
}

func TestConversationProviderPrefsIgnoresPinnedIgnoredProvider(t *testing.T) {
	conv := &Conversation{ProviderOnly: "deepinfra/turbo", AllowFallbacks: false}

	prefs := conversationProviderPrefs(conv, []string{"DeepInfra"}, false)
	if prefs == nil || len(prefs.Only) != 0 {
		t.Fatalf("ignored pin still sent: %+v", prefs)
	}
	if len(prefs.Ignore) != 1 || prefs.Ignore[0] != "DeepInfra" {
		t.Fatalf("ignore list = %+v", prefs.Ignore)
	}

	prefs = conversationProviderPrefs(conv, []string{"groq"}, false)
	if len(prefs.Only) != 1 || prefs.Only[0] != "deepinfra/turbo" || prefs.AllowFallbacks == nil || *prefs.AllowFallbacks {
		t.Fatalf("pinned prefs = %+v", prefs)
	}

	if prefs := conversationProviderPrefs(&Conversation{}, nil, false); prefs != nil {
		t.Fatalf("empty prefs = %+v", prefs)
	}

	prefs = conversationProviderPrefs(&Conversation{}, nil, true)
	if prefs == nil || prefs.DataCollection != "deny" {
		t.Fatalf("no-retention prefs = %+v", prefs)
	}
}

func TestParseSSELine(t *testing.T) {
	cases := []struct {
		in   string
		data string
		done bool
	}{
		{"data: {\"a\":1}\n", `{"a":1}`, false},
		{"data: {\"a\":1}\r\n", `{"a":1}`, false},
		{"data:[DONE]\n", "", true},
		{"data: [DONE]\r\n", "", true},
		{": OPENROUTER PROCESSING\n", "", false},
		{"\n", "", false},
		{"event: meta\n", "", false},
		{"data:  spaced  \n", "spaced", false},
	}
	for _, tc := range cases {
		data, done := parseSSELine(tc.in)
		if data != tc.data || done != tc.done {
			t.Errorf("parseSSELine(%q) = (%q, %v), want (%q, %v)", tc.in, data, done, tc.data, tc.done)
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	if got := parseRetryAfter("7"); got != 7 {
		t.Errorf("seconds = %d", got)
	}
	if got := parseRetryAfter("0"); got != 1 {
		t.Errorf("clamp low = %d", got)
	}
	if got := parseRetryAfter("9999"); got != 120 {
		t.Errorf("clamp high = %d", got)
	}
	if got := parseRetryAfter(""); got != defaultRetryAfter {
		t.Errorf("empty = %d", got)
	}
	if got := parseRetryAfter("not-a-date"); got != defaultRetryAfter {
		t.Errorf("garbage = %d", got)
	}
	future := time.Now().Add(10 * time.Second).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(future); got < 8 || got > 10 {
		t.Errorf("http date = %d", got)
	}
}

func TestChatRegenerateReusesResearchWithoutTools(t *testing.T) {
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		emitTextResponse(w, "Rewritten answer", []string{"Rewritten ", "answer"})
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	ctx := context.Background()
	conv, err := env.s.store.createConversation(ctx, env.profile.ID,
		providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	if err != nil {
		t.Fatalf("createConversation: %v", err)
	}
	if _, _, err := env.s.store.appendUserMessage(ctx, env.profile.ID, conv.ID,
		providerOpenRouter, "test/model", "who is the protagonist?", nil); err != nil {
		t.Fatalf("appendUserMessage: %v", err)
	}

	steps := []ChatStep{{
		ID:      "step-1",
		Tool:    "web_search",
		Query:   "dungeon light novel protagonist",
		Status:  "completed",
		Result:  `{"query":"dungeon light novel protagonist","results":[{"title":"Example result","url":"https://example.com/a"}]}`,
		Sources: []Citation{{URL: "https://example.com/a", Title: "Example result"}},
	}}
	citations := []Citation{{URL: "https://example.com/a", Title: "Example result"}}
	run := &ToolRun{Enabled: true, MaxCalls: 3, Calls: 1, Searches: 1, Activities: activitiesFromSteps(steps)}
	assistantID := newID()
	if err := env.s.store.saveAssistant(ctx, env.profile.ID, conv.ID, assistantID,
		"Old answer", "Old reasoning", steps, citations, run, false); err != nil {
		t.Fatalf("saveAssistant: %v", err)
	}

	body := fmt.Sprintf(`{"conversationId":%q,"action":"regenerate","messageId":%q,"reuseTools":true,"toolsEnabled":true,"maxToolCalls":9}`,
		conv.ID, assistantID)
	rec := postChat(t, env.s, env.profile, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	if strings.Contains(gotBody, `"tools":`) {
		t.Fatalf("rewrite must not offer server tools:\n%s", gotBody)
	}
	for _, want := range []string{
		"This reply is being produced from research that already ran",
		"Example result",
		"https://example.com/a",
	} {
		if !strings.Contains(gotBody, want) {
			t.Fatalf("upstream body missing %q:\n%s", want, gotBody)
		}
	}

	saved, err := env.s.store.getConversation(ctx, env.profile.ID, conv.ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	last := saved.Messages[len(saved.Messages)-1]
	if last.Content != "Rewritten answer" {
		t.Fatalf("content = %q, want the rewritten answer", last.Content)
	}
	if len(last.Steps) != 1 || last.Steps[0].ID != "step-1" {
		t.Fatalf("steps after rewrite = %+v, want the original step", last.Steps)
	}
	if last.ToolRun == nil || last.ToolRun.Calls != 1 || last.ToolRun.Searches != 1 {
		t.Fatalf("tool run after rewrite = %+v", last.ToolRun)
	}
	if len(last.Citations) != 1 || last.Citations[0].URL != "https://example.com/a" {
		t.Fatalf("citations after rewrite = %+v", last.Citations)
	}
}

func TestChatReuseToolsRejectsOtherActions(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("upstream must not be called")
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	conv, _ := env.s.store.createConversation(context.Background(), env.profile.ID,
		providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")

	rec := postChat(t, env.s, env.profile,
		fmt.Sprintf(`{"conversationId":%q,"content":"hi","reuseTools":true}`, conv.ID))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
}

func TestChatReuseToolsRequiresResearch(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("upstream must not be called")
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	ctx := context.Background()
	conv, _ := env.s.store.createConversation(ctx, env.profile.ID,
		providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	if _, _, err := env.s.store.appendUserMessage(ctx, env.profile.ID, conv.ID,
		providerOpenRouter, "test/model", "question", nil); err != nil {
		t.Fatalf("appendUserMessage: %v", err)
	}
	assistantID := newID()
	if err := env.s.store.saveAssistant(ctx, env.profile.ID, conv.ID, assistantID,
		"plain answer", "", nil, nil, nil, false); err != nil {
		t.Fatalf("saveAssistant: %v", err)
	}

	rec := postChat(t, env.s, env.profile,
		fmt.Sprintf(`{"conversationId":%q,"action":"regenerate","messageId":%q,"reuseTools":true}`, conv.ID, assistantID))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
}

func TestChatSkipsClearedAnswerInHistory(t *testing.T) {
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		emitTextResponse(w, "Second answer", []string{"Second answer"})
	}))
	defer upstream.Close()

	env := newTestEnv(t, upstream)
	ctx := context.Background()
	conv, err := env.s.store.createConversation(ctx, env.profile.ID,
		providerOpenRouter, "test/model", "", "", "", true, true, defaultToolCalls, "")
	if err != nil {
		t.Fatalf("createConversation: %v", err)
	}
	if _, _, err := env.s.store.appendUserMessage(ctx, env.profile.ID, conv.ID,
		providerOpenRouter, "test/model", "first question", nil); err != nil {
		t.Fatalf("appendUserMessage: %v", err)
	}
	steps := []ChatStep{{ID: "step-1", Tool: "web_search", Query: "q", Status: "completed"}}
	if err := env.s.store.saveAssistant(ctx, env.profile.ID, conv.ID, newID(),
		"", "", steps, nil, &ToolRun{Enabled: true, MaxCalls: 3, Calls: 1}, false); err != nil {
		t.Fatalf("saveAssistant: %v", err)
	}

	rec := postChat(t, env.s, env.profile,
		fmt.Sprintf(`{"conversationId":%q,"content":"second question"}`, conv.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(gotBody, `"role":"assistant"`) {
		t.Fatalf("history must not include the cleared answer:\n%s", gotBody)
	}
	for _, want := range []string{"first question", "second question"} {
		if !strings.Contains(gotBody, want) {
			t.Fatalf("upstream body missing %q:\n%s", want, gotBody)
		}
	}
}
