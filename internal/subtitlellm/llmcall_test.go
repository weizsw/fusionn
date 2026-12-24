package subtitlellm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// splitCheckQuestion builds the single schema-bound question used by the
// shared-call tests.
func splitCheckQuestion() llmQuestion[map[int]bool] {
	return llmQuestion[map[int]bool]{
		source:      "bundle-fingerprint",
		prompt:      splitCheckPrompt,
		schemaName:  "split_check",
		schema:      splitCheckSchema,
		view:        map[string]any{"items": []map[string]any{{"id": 0, "zh": []string{"甲"}, "en": []string{"A"}}}},
		cachePrefix: "split-",
		errorPrefix: "split check",
		validate: func(content json.RawMessage) (map[int]bool, error) {
			return validateSplitCheckResponse(content, 1)
		},
	}
}

// chatCompletion writes an OpenAI chat completion envelope with content.
func chatCompletion(w http.ResponseWriter, content string) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model": "resolved-test-model",
		"choices": []any{
			map[string]any{"finish_reason": "stop", "message": map[string]any{"content": content}},
		},
		"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 2},
	})
}

func TestAskModelCacheHitAndTouchThroughHTTPAdapter(t *testing.T) {
	var calls int
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		chatCompletion(w, `{"items":[{"id":0,"same":true}]}`)
	}))
	defer server.Close()

	cfg := testConfig(t, server.URL+"/v1")
	cacheDir := t.TempDir()
	port := httpChatPort{client: server.Client(), endpoint: server.URL + "/v1/chat/completions", apiKey: "secret-key"}
	question := splitCheckQuestion()

	first := askModel(context.Background(), question, cfg, cacheDir, port)
	if first.Err != nil {
		t.Fatalf("first call error = %v", first.Err)
	}
	if first.Record == nil || len(first.Record.Attempts) != 1 || first.Record.CacheHit {
		t.Fatalf("first record = %+v", first.Record)
	}
	if first.Accounting.Requests != 1 || first.Accounting.CacheHits != 0 {
		t.Fatalf("first accounting = %+v", first.Accounting)
	}
	if !first.Value[0] || calls != 1 {
		t.Fatalf("value = %v calls = %d", first.Value, calls)
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("cache entries = %v, err = %v", entries, err)
	}
	path := filepath.Join(cacheDir, entries[0].Name())
	if !strings.HasPrefix(entries[0].Name(), "split-") || !strings.HasSuffix(entries[0].Name(), ".json") {
		t.Fatalf("cache file name = %q, want split-<key>.json", entries[0].Name())
	}

	aged := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(path, aged, aged); err != nil {
		t.Fatal(err)
	}

	second := askModel(context.Background(), question, cfg, cacheDir, port)
	if second.Err != nil {
		t.Fatalf("second call error = %v", second.Err)
	}
	if second.Accounting.Requests != 0 || second.Accounting.CacheHits != 1 {
		t.Fatalf("second accounting = %+v", second.Accounting)
	}
	if !second.Value[0] || calls != 1 {
		t.Fatalf("second value = %v calls = %d, want cache hit", second.Value, calls)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().After(aged.Add(24 * time.Hour)) {
		t.Errorf("cache hit did not touch %s: mtime = %v", path, info.ModTime())
	}
}

func TestAskModelCorruptCacheRemovedAndReported(t *testing.T) {
	t.Run("truncated json", func(t *testing.T) {
		var calls int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			chatCompletion(w, `{"items":[{"id":0,"same":true}]}`)
		}))
		defer server.Close()

		cfg := testConfig(t, server.URL+"/v1")
		cacheDir := t.TempDir()
		port := httpChatPort{client: server.Client(), endpoint: server.URL + "/v1/chat/completions"}
		question := splitCheckQuestion()

		if first := askModel(context.Background(), question, cfg, cacheDir, port); first.Err != nil {
			t.Fatal(first.Err)
		}
		entries, err := os.ReadDir(cacheDir)
		if err != nil || len(entries) != 1 {
			t.Fatalf("cache entries = %v, err = %v", entries, err)
		}
		path := filepath.Join(cacheDir, entries[0].Name())
		writeFile(t, path, "{not json")

		call := askModel(context.Background(), question, cfg, cacheDir, port)
		if call.Err != nil {
			t.Fatalf("recovered call error = %v", call.Err)
		}
		if calls != 2 || call.Accounting.Requests != 1 || call.Accounting.CacheHits != 0 {
			t.Fatalf("calls=%d accounting=%+v, want re-request", calls, call.Accounting)
		}
		if call.Corruption == nil || call.Corruption.Path != path || !strings.Contains(call.Corruption.reportReason(""), "cache") {
			t.Fatalf("corruption = %+v, want path %s with cache reason", call.Corruption, path)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("recovered cache was not rewritten: %v", err)
		}
	})

	t.Run("invalid cached answer", func(t *testing.T) {
		var calls int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			chatCompletion(w, `{"items":[{"id":0,"same":true}]}`)
		}))
		defer server.Close()

		cfg := testConfig(t, server.URL+"/v1")
		cacheDir := t.TempDir()
		port := httpChatPort{client: server.Client(), endpoint: server.URL + "/v1/chat/completions"}
		question := splitCheckQuestion()

		if first := askModel(context.Background(), question, cfg, cacheDir, port); first.Err != nil {
			t.Fatal(first.Err)
		}
		entries, _ := os.ReadDir(cacheDir)
		path := filepath.Join(cacheDir, entries[0].Name())
		var record cacheRecord
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
		record.Response = json.RawMessage(`{"items":[]}`)
		invalid, err := json.Marshal(&record)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, string(invalid))

		call := askModel(context.Background(), question, cfg, cacheDir, port)
		if call.Err != nil {
			t.Fatalf("recovered call error = %v", call.Err)
		}
		if calls != 2 || call.Corruption == nil {
			t.Fatalf("calls=%d corruption=%+v, want invalid cached answer removed and reported", calls, call.Corruption)
		}
	})
}

func TestAskModelRetryableRetryThroughHTTPAdapter(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			http.Error(w, "upstream overloaded", http.StatusInternalServerError)
			return
		}
		chatCompletion(w, `{"items":[{"id":0,"same":true}]}`)
	}))
	defer server.Close()

	cfg := testConfig(t, server.URL+"/v1")
	cfg.Retries = 1
	port := httpChatPort{client: server.Client(), endpoint: server.URL + "/v1/chat/completions"}
	question := splitCheckQuestion()

	call := askModel(context.Background(), question, cfg, t.TempDir(), port)
	if call.Err != nil {
		t.Fatalf("call error = %v, want retry success", call.Err)
	}
	if calls != 2 || call.Accounting.Requests != 2 {
		t.Fatalf("calls=%d requests=%d, want 2 attempts", calls, call.Accounting.Requests)
	}
	if len(call.Retries) != 1 || !strings.Contains(call.Retries[0], "HTTP 500") {
		t.Fatalf("retries = %v, want one HTTP 500 retry", call.Retries)
	}
	if call.Record == nil || len(call.Record.Attempts) != 2 || call.Record.Attempts[0].Error == "" {
		t.Fatalf("attempt record = %+v, want first attempt error recorded", call.Record)
	}
}

func TestAskModelNonRetryableStopsThroughHTTPAdapter(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, "bad request", http.StatusBadRequest)
	}))
	defer server.Close()

	cfg := testConfig(t, server.URL+"/v1")
	cfg.Retries = 3
	port := httpChatPort{client: server.Client(), endpoint: server.URL + "/v1/chat/completions"}
	question := splitCheckQuestion()

	call := askModel(context.Background(), question, cfg, t.TempDir(), port)
	if call.Err == nil || call.Kind != llmCallDegradable {
		t.Fatalf("err = %v kind = %d, want degradable non-retryable error", call.Err, call.Kind)
	}
	if calls != 1 || call.Accounting.Requests != 1 {
		t.Fatalf("calls=%d requests=%d, want stop after one non-retryable attempt", calls, call.Accounting.Requests)
	}
	if !strings.Contains(call.Err.Error(), "HTTP 400") || !strings.Contains(call.Err.Error(), "split check") {
		t.Fatalf("error = %v, want prefixed HTTP 400", call.Err)
	}
	if len(call.Retries) != 0 {
		t.Fatalf("retries = %v, want none for non-retryable failure", call.Retries)
	}
}

func TestAskModelInvalidAnswerRetriedThroughHTTPAdapter(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			chatCompletion(w, "not valid json")
			return
		}
		chatCompletion(w, `{"items":[{"id":0,"same":true}]}`)
	}))
	defer server.Close()

	cfg := testConfig(t, server.URL+"/v1")
	cfg.Retries = 1
	port := httpChatPort{client: server.Client(), endpoint: server.URL + "/v1/chat/completions"}
	question := splitCheckQuestion()

	call := askModel(context.Background(), question, cfg, t.TempDir(), port)
	if call.Err != nil {
		t.Fatalf("call error = %v, want invalid answer retried to success", call.Err)
	}
	if calls != 2 || call.Accounting.Requests != 2 {
		t.Fatalf("calls=%d requests=%d, want invalid answer retried", calls, call.Accounting.Requests)
	}
	if len(call.Retries) != 1 || !strings.Contains(call.Retries[0], "invalid split check JSON") {
		t.Fatalf("retries = %v, want invalid JSON retry reason", call.Retries)
	}
}

// errorTransport fails every request with an error carrying the API key.
type errorTransport struct{ err error }

func (t errorTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, t.err }

func TestAskModelRedactsAPIKeyThroughHTTPAdapter(t *testing.T) {
	cfg := testConfig(t, "http://unused.invalid/v1")
	cfg.APIKey = "secret-key"
	cfg.Retries = 1
	port := httpChatPort{
		client:   &http.Client{Transport: errorTransport{err: errors.New("dial failed with secret-key")}},
		endpoint: "http://unused.invalid/v1/chat/completions",
		apiKey:   "secret-key",
	}
	call := askModel(context.Background(), splitCheckQuestion(), cfg, t.TempDir(), port)
	if call.Err == nil {
		t.Fatal("expected error from failing transport")
	}
	if len(call.Retries) == 0 || strings.Contains(call.Retries[0], "secret-key") {
		t.Fatalf("retries = %v, want redacted retry reasons", call.Retries)
	}
	if call.Record == nil || len(call.Record.Attempts) == 0 || strings.Contains(call.Record.Attempts[0].Error, "secret-key") {
		t.Fatalf("attempt record = %+v, want redacted attempt errors", call.Record)
	}
	if !strings.Contains(call.Record.Attempts[0].Error, "[REDACTED]") {
		t.Fatalf("attempt error = %q, want redacted credential", call.Record.Attempts[0].Error)
	}
}

func TestAskModelCacheWriteFailureTolerated(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root bypasses file permissions")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chatCompletion(w, `{"items":[{"id":0,"same":true}]}`)
	}))
	defer server.Close()

	cfg := testConfig(t, server.URL+"/v1")
	cacheDir := t.TempDir()
	if err := os.Chmod(cacheDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(cacheDir, 0o755) }) //nolint:errcheck

	buf := capturePanicLogs(t)
	port := httpChatPort{client: server.Client(), endpoint: server.URL + "/v1/chat/completions"}
	call := askModel(context.Background(), splitCheckQuestion(), cfg, cacheDir, port)
	if call.Err != nil {
		t.Fatalf("cache write failure failed the call: %v", call.Err)
	}
	if call.WriteErr == nil {
		t.Fatal("expected the cache write error to be surfaced on the call result")
	}
	if !call.Value[0] || call.Accounting.Requests != 1 {
		t.Fatalf("value = %v accounting = %+v, want valid answer", call.Value, call.Accounting)
	}
	// Every later run pays for the same request again, so the default level
	// must show it.
	if logs := buf.String(); !strings.Contains(logs, " WARN ") || !strings.Contains(logs, "event=cache_write_failed") {
		t.Fatalf("cache write failure is not a WARN:\n%s", logs)
	}
}

// A corrupt record in a directory that refuses removal is still only a cache
// miss for a post-window phase, while alignment keeps it fatal.
func TestAskModelUnremovableCorruptCache(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root bypasses file permissions")
	}
	for _, tc := range []struct {
		name, content string
	}{
		{"truncated json", "{not json"},
		{"invalid cached answer", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := newCannedPort(map[string]string{"split_check": `{"items":[{"id":0,"same":true}]}`})
			cfg := testConfig(t, "http://unused.invalid/v1")
			cacheDir := t.TempDir()
			if first := askModel(context.Background(), splitCheckQuestion(), cfg, cacheDir, port); first.Err != nil {
				t.Fatal(first.Err)
			}
			entries, err := os.ReadDir(cacheDir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("cache entries = %v, err = %v", entries, err)
			}
			path := filepath.Join(cacheDir, entries[0].Name())
			content := tc.content
			if content == "" {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var record cacheRecord
				if err := json.Unmarshal(data, &record); err != nil {
					t.Fatal(err)
				}
				record.Response = json.RawMessage(`{"items":[]}`)
				invalid, err := json.Marshal(&record)
				if err != nil {
					t.Fatal(err)
				}
				content = string(invalid)
			}
			writeFile(t, path, content)
			if err := os.Chmod(cacheDir, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(cacheDir, 0o755) }) //nolint:errcheck

			phase := askModel(context.Background(), splitCheckQuestion(), cfg, cacheDir, port)
			if phase.Err != nil || phase.Accounting.Requests != 1 || !phase.Value[0] {
				t.Fatalf("phase call = %+v, want a fresh answer", phase)
			}
			if phase.Corruption == nil || phase.Corruption.Path != path {
				t.Fatalf("corruption = %+v, want it reported for %s", phase.Corruption, path)
			}

			align := splitCheckQuestion()
			align.cacheReadFatal = true
			if fatal := askModel(context.Background(), align, cfg, cacheDir, port); fatal.Err == nil || fatal.Kind != llmCallCacheIO {
				t.Fatalf("align-style removal error = %v kind %d, want fatal cache I/O", fatal.Err, fatal.Kind)
			}
		})
	}
}

// An unreadable post-window phase cache is treated as a miss (matching the
// phase behavior before the shared module), while alignment keeps it fatal.
func TestAskModelUnreadableCacheMissForPhase(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root bypasses file permissions")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chatCompletion(w, `{"items":[{"id":0,"same":true}]}`)
	}))
	defer server.Close()

	cfg := testConfig(t, server.URL+"/v1")
	cacheDir := t.TempDir()
	port := httpChatPort{client: server.Client(), endpoint: server.URL + "/v1/chat/completions"}

	if first := askModel(context.Background(), splitCheckQuestion(), cfg, cacheDir, port); first.Err != nil {
		t.Fatal(first.Err)
	}
	entries, _ := os.ReadDir(cacheDir)
	path := filepath.Join(cacheDir, entries[0].Name())
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0o644) }) //nolint:errcheck

	phase := askModel(context.Background(), splitCheckQuestion(), cfg, cacheDir, port)
	if phase.Err != nil {
		t.Fatalf("phase call failed on unreadable cache: %v", phase.Err)
	}
	if phase.Accounting.Requests != 1 || phase.Accounting.CacheHits != 0 || !phase.Value[0] {
		t.Fatalf("phase call = %+v, want cache miss then fresh answer", phase)
	}
	// The fresh request clears the permission-bit removal itself; make the
	// file unreadable again for the alignment-style call.
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}

	fatalQuestion := splitCheckQuestion()
	fatalQuestion.cacheReadFatal = true
	fatal := askModel(context.Background(), fatalQuestion, cfg, cacheDir, port)
	if fatal.Err == nil || fatal.Kind != llmCallCacheIO {
		t.Fatalf("align-style read error = %v kind %d, want fatal cache I/O", fatal.Err, fatal.Kind)
	}
}

// cannedPort is an in-memory chatPort returning canned answers keyed by
// schema name, with no HTTP server.
type cannedPort struct {
	mu      sync.Mutex
	answers map[string]string
	total   int
}

func newCannedPort(answers map[string]string) *cannedPort {
	return &cannedPort{answers: answers}
}

func (p *cannedPort) send(_ context.Context, req chatRequest) (*attemptRecord, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.total++
	content, ok := p.answers[req.schemaName]
	if !ok {
		return nil, false, errors.New("no canned answer for schema " + req.schemaName)
	}
	return &attemptRecord{Model: "canned-model", FinishReason: "stop", Content: content}, false, nil
}

func (p *cannedPort) totalCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}

// TestCheckSplitsThroughInMemoryAdapter proves the chatPort seam: a phase asks
// its schema-bound question through the in-memory adapter without HTTP, reuses
// its cache, and reports a corrupt record in its own audit.
func TestCheckSplitsThroughInMemoryAdapter(t *testing.T) {
	port := newCannedPort(map[string]string{
		"split_check": `{"items":[{"id":0,"same":true}]}`,
	})
	engine := &Engine{port: port}
	cfg := testConfig(t, "http://unused.invalid/v1")
	cfg.EnChars, cfg.ZhChars = 40, 20
	cfg.Retries = 0
	bundle, mapping := londonInputs()
	cacheDir := t.TempDir()

	checks, audit, requests, hits := engine.checkSplits(context.Background(), bundle, mapping.Groups, cfg, cacheDir)
	if requests != 1 || hits != 0 || audit.Asked != 1 || audit.Confirmed != 1 || len(checks) != 1 || !checks[0].Same {
		t.Fatalf("checks=%+v audit=%+v requests=%d hits=%d", checks, audit, requests, hits)
	}
	if port.totalCalls() != 1 {
		t.Fatalf("canned port calls = %d, want 1", port.totalCalls())
	}

	again, _, requests, hits := engine.checkSplits(context.Background(), bundle, mapping.Groups, cfg, cacheDir)
	if requests != 0 || hits != 1 || len(again) != 1 || !again[0].Same {
		t.Fatalf("cached run: checks=%+v requests=%d hits=%d", again, requests, hits)
	}
	if port.totalCalls() != 1 {
		t.Fatalf("cached run sent %d canned calls, want 1", port.totalCalls())
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("cache entries = %v, err = %v", entries, err)
	}
	path := filepath.Join(cacheDir, entries[0].Name())
	writeFile(t, path, "{corrupt")

	recovered, audit, requests, hits := engine.checkSplits(context.Background(), bundle, mapping.Groups, cfg, cacheDir)
	if requests != 1 || hits != 0 || len(recovered) != 1 || !recovered[0].Same {
		t.Fatalf("recovered run: checks=%+v requests=%d hits=%d", recovered, requests, hits)
	}
	if len(audit.CacheCorrupted) != 1 || audit.CacheCorrupted[0].Path != path {
		t.Fatalf("audit.CacheCorrupted = %+v, want removed %s", audit.CacheCorrupted, path)
	}
	if port.totalCalls() != 2 {
		t.Fatalf("recovered run did not re-ask through the port: calls = %d", port.totalCalls())
	}
}
