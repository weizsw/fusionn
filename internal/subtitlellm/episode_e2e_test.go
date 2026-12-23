package subtitlellm

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fusionn/internal/config"
	"github.com/fusionn/internal/executor"
)

// wordTimingAdapter is the in-memory test adapter for WordTimingPort. It
// records each call, can return chosen words or an error, and can block until
// the context is canceled to prove base alignment is cancelled.
type wordTimingAdapter struct {
	mu       sync.Mutex
	calls    [][]int
	words    WordTimings
	err      error
	block    chan struct{}
	canceled atomic.Bool
	started  chan struct{}
}

func (w *wordTimingAdapter) AlignWordCues(ctx context.Context, _ string, cues []Cue, _ config.LLMConfig, _ *executor.FFProbeOutput) (WordTimings, error) {
	ids := make([]int, len(cues))
	for i, c := range cues {
		ids[i] = c.ID
	}
	w.mu.Lock()
	w.calls = append(w.calls, ids)
	w.mu.Unlock()
	if w.started != nil {
		select {
		case <-w.started:
		default:
			close(w.started)
		}
	}
	if w.block != nil {
		select {
		case <-ctx.Done():
			w.canceled.Store(true)
			return nil, ctx.Err()
		case <-w.block:
		}
	}
	if ctx.Err() != nil {
		w.canceled.Store(true)
		return nil, ctx.Err()
	}
	if w.err != nil {
		return nil, w.err
	}
	out := WordTimings{}
	for _, c := range cues {
		if ws, ok := w.words[c.ID]; ok {
			out[c.ID] = ws
		}
	}
	return out, nil
}

func (w *wordTimingAdapter) callIDs() [][]int {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([][]int, len(w.calls))
	copy(out, w.calls)
	return out
}

func episodeConfig(t *testing.T) config.LLMConfig {
	t.Helper()
	return config.LLMConfig{
		BaseURL:        "http://unused.invalid/v1",
		Model:          "test-model",
		ResponseFormat: config.ResponseFormatJSONObject,
		TimeoutSeconds: 5,
		Workers:        1,
		Retries:        0,
		WindowSeconds:  210,
		OverlapSeconds: 15,
		CacheEnabled:   true,
		CacheDir:       t.TempDir(),
		EnChars:        65,
		ZhChars:        25,
		EnGapMS:        400,
		ZhGapMS:        500,
		SpanMS:         5500,
		FillGapMS:      500,
	}
}

func episodeInputs() Bundle {
	bundle := makeBundle(
		[]Cue{
			{ID: 1, Start: 1000, End: 3000, Display: "Hello"},
			{ID: 2, Start: 4000, End: 6000, Display: "[phone ringing]"},
		},
		[]Cue{
			{ID: 1, Start: 1000, End: 3000, Display: "你好"},
			{ID: 2, Start: 4000, End: 6000, Display: "【三天后】"},
		},
	)
	return bundle
}

// TestPlanEpisodeNativeThroughInMemoryAdapters drives the whole entry point
// with the in-memory LLM adapter and word-timing adapter, with no HTTP server.
func TestPlanEpisodeNativeThroughInMemoryAdapters(t *testing.T) {
	bundle := episodeInputs()
	port := newCannedPort(map[string]string{
		"subtitle_mapping": `{"alignments":[{"en_ids":[1],"zh_ids":[1],"layer":"bottom","kind":"dialogue"},{"en_ids":[2],"zh_ids":[2],"layer":"bottom","kind":"dialogue"}]}`,
		"split_check":      `{"items":[{"id":0,"same":true}]}`,
		"screen_plan":      `{"plans":[]}`,
		"semantic_recheck": `{"rechecks":[]}`,
	})
	cfg := episodeConfig(t)
	cfg.Workers = 2
	cfg.WordAlignURL = "http://word-align.invalid"

	word := &wordTimingAdapter{}
	rendered, audit, err := PlanEpisode(context.Background(), EpisodeRequest{
		Bundle: bundle, Config: cfg, Style: renderTestStyle(), Width: 1920, Height: 1080,
		VideoPath:  "/tmp/episode.mkv",
		Engine:     &Engine{port: port},
		WordTiming: word,
	})
	if err != nil {
		t.Fatalf("PlanEpisode: %v", err)
	}
	if len(rendered) == 0 || !strings.Contains(string(rendered), HeaderMarker) || !strings.Contains(string(rendered), "你好") || !strings.Contains(string(rendered), "Hello") {
		t.Fatalf("rendered output missing expected content:\n%s", rendered)
	}
	if audit.ScreenPlans == nil {
		t.Fatalf("audit screen plans missing")
	}
	if port.totalCalls() == 0 {
		t.Fatal("in-memory LLM port was not called")
	}
}

// TestPlanEpisodeTranslatedSkipsModelAndProbe proves translated mode does not
// ask the model and still renders.
func TestPlanEpisodeTranslatedSkipsModelAndProbe(t *testing.T) {
	bundle := makeBundle(
		[]Cue{{ID: 1, Start: 1000, End: 3000, Display: "Hello"}},
		[]Cue{{ID: 1, Start: 1000, End: 3000, Display: "你好"}},
	)
	port := newCannedPort(nil)
	cfg := episodeConfig(t)
	cfg.CacheEnabled = false
	word := &wordTimingAdapter{}
	rendered, audit, err := PlanEpisode(context.Background(), EpisodeRequest{
		Bundle: bundle, Config: cfg, Style: renderTestStyle(), Width: 1920, Height: 1080,
		Translated: true, Engine: &Engine{port: port}, WordTiming: word,
	})
	if err != nil {
		t.Fatalf("PlanEpisode translated: %v", err)
	}
	if port.totalCalls() != 0 {
		t.Fatalf("model calls = %d, want 0", port.totalCalls())
	}
	if len(word.callIDs()) != 0 {
		t.Fatalf("word alignment calls = %v, want none", word.callIDs())
	}
	if audit.Provenance == nil || audit.Provenance.Source != OriginTranslation {
		t.Fatalf("provenance = %+v, want translation", audit.Provenance)
	}
	if !strings.Contains(string(rendered), "Hello") || !strings.Contains(string(rendered), "你好") {
		t.Fatalf("rendered translated output missing text:\n%s", rendered)
	}
}

// TestPlanEpisodeWordAlignmentOffSkipsPort proves word alignment is not
// invoked when disabled.
func TestPlanEpisodeWordAlignmentOffSkipsPort(t *testing.T) {
	bundle := episodeInputs()
	port := newCannedPort(map[string]string{
		"subtitle_mapping": `{"alignments":[{"en_ids":[1],"zh_ids":[1],"layer":"bottom","kind":"dialogue"},{"en_ids":[2],"zh_ids":[2],"layer":"bottom","kind":"dialogue"}]}`,
	})
	cfg := episodeConfig(t)
	cfg.CacheEnabled = false
	word := &wordTimingAdapter{}
	_, _, err := PlanEpisode(context.Background(), EpisodeRequest{
		Bundle: bundle, Config: cfg, Style: renderTestStyle(), Width: 1920, Height: 1080,
		Engine: &Engine{port: port}, WordTiming: word,
	})
	if err != nil {
		t.Fatalf("PlanEpisode: %v", err)
	}
	if len(word.callIDs()) != 0 {
		t.Fatalf("word alignment calls = %v, want none when WordAlignURL is empty", word.callIDs())
	}
}

// TestPlanEpisodeAlignFailureCancelsWordAlignment proves an Align failure
// cancels in-flight base word alignment before returning.
func TestPlanEpisodeAlignFailureCancelsWordAlignment(t *testing.T) {
	bundle := makeBundle(
		[]Cue{{ID: 1, Start: 1000, End: 6000, Display: "The first part of a long English sentence\nand then the second part."}},
		[]Cue{{ID: 1, Start: 1000, End: 6000, Display: "长句子的第一部分和第二部分。"}},
	)
	cfg := episodeConfig(t)
	cfg.CacheEnabled = false
	cfg.EnChars = 30
	cfg.WordAlignURL = "http://word-align.invalid"
	// The first mapping request fails as a fatal request-creation error after
	// the base word alignment goroutine has started.
	block := make(chan struct{})
	started := make(chan struct{})
	word := &wordTimingAdapter{block: block, started: started}
	failPort := &failingPort{schema: "subtitle_mapping", err: errors.New("align failed"), fatal: true}
	defer close(block)
	done := make(chan error, 1)
	go func() {
		_, _, err := PlanEpisode(context.Background(), EpisodeRequest{
			Bundle: bundle, Config: cfg, Style: renderTestStyle(), Width: 1920, Height: 1080,
			VideoPath: "/tmp/episode.mkv", Engine: &Engine{port: failPort}, WordTiming: word,
		})
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("word alignment did not start")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected alignment failure error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("PlanEpisode did not return after alignment failure")
	}
	if !word.canceled.Load() {
		t.Fatal("in-flight word alignment was not cancelled on alignment failure")
	}
}

type failingPort struct {
	schema string
	err    error
	fatal  bool
}

func (p *failingPort) send(_ context.Context, req chatRequest) (*attemptRecord, bool, error) {
	if req.schemaName == p.schema {
		if p.fatal {
			// A nil attempt with a non-retryable error is a fatal failure.
			return nil, false, p.err
		}
		return &attemptRecord{Error: p.err.Error()}, false, p.err
	}
	return &attemptRecord{Model: "canned-model", FinishReason: "stop", Content: `{}`}, false, nil
}

// TestPlanEpisodeRenderFailureKeepsAlignmentArtifacts proves OnAligned runs
// before rendering and persists artifacts even when rendering fails.
func TestPlanEpisodeRenderFailureKeepsAlignmentArtifacts(t *testing.T) {
	bundle := episodeInputs()
	port := newCannedPort(map[string]string{
		"subtitle_mapping": `{"alignments":[{"en_ids":[1],"zh_ids":[1],"layer":"bottom","kind":"dialogue"},{"en_ids":[2],"zh_ids":[2],"layer":"bottom","kind":"dialogue"}]}`,
	})
	cfg := episodeConfig(t)
	cfg.CacheEnabled = false

	// Force renderer failure by supplying invalid style dimensions.
	style := renderTestStyle()
	style.PlayResX = 0
	style.PlayResY = 0
	var alignedCalled atomic.Bool
	dir := t.TempDir()
	_, _, err := PlanEpisode(context.Background(), EpisodeRequest{
		Bundle: bundle, Config: cfg, Style: style, Width: 1920, Height: 1080,
		Engine: &Engine{port: port},
		Hooks: EpisodeHooks{
			OnAligned: func(_ context.Context, b Bundle, m Mapping, a Audit) error {
				alignedCalled.Store(true)
				data, mErr := json.Marshal(m)
				if mErr != nil {
					return mErr
				}
				return os.WriteFile(filepath.Join(dir, "mapping.json"), data, 0644)
			},
		},
	})
	if err == nil {
		t.Fatal("expected render failure")
	}
	if !alignedCalled.Load() {
		t.Fatal("OnAligned was not called before render failure")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "mapping.json")); statErr != nil {
		t.Fatalf("alignment artifact was not persisted before render failure: %v", statErr)
	}
}

// TestPlanEpisodeCacheHitAndCorruptRecord exercises the shared cache across a
// full PlanEpisode run with the in-memory port: a hit doesn't ask the model
// again, and a corrupt record is removed and re-requested with the same output.
func TestPlanEpisodeCacheHitAndCorruptRecord(t *testing.T) {
	bundle := episodeInputs()
	port := newCannedPort(map[string]string{
		"subtitle_mapping": `{"alignments":[{"en_ids":[1],"zh_ids":[1],"layer":"bottom","kind":"dialogue"},{"en_ids":[2],"zh_ids":[2],"layer":"bottom","kind":"dialogue"}]}`,
	})
	cfg := episodeConfig(t)
	req := EpisodeRequest{Bundle: bundle, Config: cfg, Style: renderTestStyle(), Width: 1920, Height: 1080, Engine: &Engine{port: port}}
	first, _, err := PlanEpisode(context.Background(), req)
	if err != nil {
		t.Fatalf("first PlanEpisode: %v", err)
	}
	calls := port.totalCalls()
	second, _, err := PlanEpisode(context.Background(), req)
	if err != nil {
		t.Fatalf("second PlanEpisode: %v", err)
	}
	if string(first) != string(second) {
		t.Fatal("cached rerun rendered different output")
	}
	if port.totalCalls() != calls {
		t.Fatalf("cached rerun made %d new model calls, want 0", port.totalCalls()-calls)
	}

	entries, err := os.ReadDir(filepath.Join(cfg.CacheDir, cacheNamespace))
	if err != nil || len(entries) == 0 {
		t.Fatalf("cache entries = %v, err = %v", entries, err)
	}
	path := filepath.Join(cfg.CacheDir, cacheNamespace, entries[0].Name())
	writeFile(t, path, "{corrupt")
	corrupt, _, err := PlanEpisode(context.Background(), req)
	if err != nil {
		t.Fatalf("corrupt record PlanEpisode: %v", err)
	}
	if string(first) != string(corrupt) {
		t.Fatal("corrupt recovery rendered different output")
	}
	if port.totalCalls() <= calls {
		t.Fatal("corrupt record was not re-requested through the port")
	}
}

// TestPlanEpisodeUsesDeltaScreenPlanWordAlignment exercises base and delta
// word alignment through the word-timing port: cue 1 is a base cue, and the
// screen plan cuts inside cue 2 so it becomes a post-Align delta cue.
func TestPlanEpisodeUsesDeltaScreenPlanWordAlignment(t *testing.T) {
	bundle := makeBundle(
		[]Cue{
			{ID: 1, Start: 1000, End: 6000, Display: "The first part of a long English sentence\nand then the second part."},
			{ID: 2, Start: 7000, End: 10000, Display: "Open the door now please"},
			{ID: 3, Start: 10000, End: 12000, Display: "Then close it."},
		},
		[]Cue{
			{ID: 1, Start: 1000, End: 6000, Display: "长句子的第一部分和第二部分。"},
			{ID: 2, Start: 7000, End: 9000, Display: "现在请开门"},
			{ID: 3, Start: 9000, End: 12000, Display: "然后关上。"},
		},
	)
	port := newCannedPort(map[string]string{
		"subtitle_mapping": `{"alignments":[{"en_ids":[1],"zh_ids":[1],"layer":"bottom"},{"en_ids":[2,3],"zh_ids":[2,3],"layer":"bottom"}]}`,
		"screen_plan":      `{"plans":[{"group":"en=2,3;zh=2,3","screens":[{"en":"Open the door","zh":"现在请开门"},{"en":"now please","zh":"然后关上。"},{"en":"Then close it.","zh":""}]}]}`,
	})
	cfg := episodeConfig(t)
	cfg.EnChars = 30
	cfg.WordAlignURL = "http://word-align.invalid"
	word := &wordTimingAdapter{words: WordTimings{
		1: {{Text: "The", StartMS: 1000, EndMS: 1500}},
		2: {
			{Text: "Open", StartMS: 7000, EndMS: 7500},
			{Text: "the", StartMS: 7500, EndMS: 7900},
			{Text: "door", StartMS: 7900, EndMS: 8500},
			{Text: "now", StartMS: 8500, EndMS: 9200},
			{Text: "please", StartMS: 9200, EndMS: 10000},
		},
	}}
	_, audit, err := PlanEpisode(context.Background(), EpisodeRequest{
		Bundle: bundle, Config: cfg, Style: renderTestStyle(), Width: 1920, Height: 1080,
		VideoPath: "/tmp/episode.mkv", Engine: &Engine{port: port}, WordTiming: word,
	})
	if err != nil {
		t.Fatalf("PlanEpisode: %v", err)
	}
	calls := word.callIDs()
	if len(calls) != 2 || len(calls[0]) != 1 || calls[0][0] != 1 || len(calls[1]) != 1 || calls[1][0] != 2 {
		t.Fatalf("word alignment batches = %v, want [[1] [2]]", calls)
	}
	if audit.ScreenPlans == nil || audit.ScreenPlans.Applied != 1 {
		t.Fatalf("audit.ScreenPlans = %+v, want 1 applied", audit.ScreenPlans)
	}
}

// TestPlanEpisodeAuditsScreenPlanRejections proves OnAudit runs when the
// renderer validates screen plans, merging and reporting rejected plans.
func TestPlanEpisodeAuditsScreenPlanRejections(t *testing.T) {
	bundle := makeBundle(
		[]Cue{
			{ID: 1, Start: 1000, End: 4000, Display: "First line of dialogue."},
			{ID: 2, Start: 4000, End: 7000, Display: "Second line of dialogue."},
		},
		[]Cue{
			{ID: 1, Start: 1000, End: 4000, Display: "第一句台词。"},
			{ID: 2, Start: 4000, End: 7000, Display: "第二句台词。"},
		},
	)
	port := newCannedPort(map[string]string{
		"subtitle_mapping":  `{"alignments":[{"en_ids":[1,2],"zh_ids":[1,2],"layer":"bottom","kind":"dialogue"}]}`,
		"screen_plan":       `{"plans":[{"group":"en=1,2;zh=1,2","screens":[{"en":"wrong text","zh":"第一句台词。"}]}]}`,
		"screen_plan_retry": `{"plans":[]}`,
	})
	cfg := episodeConfig(t)
	cfg.CacheEnabled = false
	var called bool
	_, audit, err := PlanEpisode(context.Background(), EpisodeRequest{
		Bundle: bundle, Config: cfg, Style: renderTestStyle(), Width: 1920, Height: 1080,
		Engine: &Engine{port: port},
		Hooks: EpisodeHooks{
			OnAligned: func(context.Context, Bundle, Mapping, Audit) error { return nil },
			OnAudit: func(_ context.Context, _ Bundle, _ Mapping, _ Audit) error {
				called = true
				return nil
			},
		},
	})
	if err != nil {
		t.Fatalf("PlanEpisode: %v", err)
	}
	if !called {
		t.Fatal("OnAudit hook was not called when screen plans were audited")
	}
	if audit.ScreenPlans == nil || audit.ScreenPlans.Applied != 0 || len(audit.ScreenPlans.Rejected) == 0 {
		t.Fatalf("audit.ScreenPlans = %+v, want rejected plan recorded", audit.ScreenPlans)
	}
}
