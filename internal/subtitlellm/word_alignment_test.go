package subtitlellm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fusionn/internal/config"
	"github.com/fusionn/internal/executor"
	"github.com/fusionn/pkg/logger"
)

func TestWordAlignmentUploadsAudioAndRestoresVideoClock(t *testing.T) {
	const text = "The first part and then the second part."
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/align" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer func() { _ = file.Close() }()
		body, _ := io.ReadAll(file)
		if string(body) != "WAV audio bytes" || header.Filename != "clip.wav" || r.FormValue("text") != text || r.FormValue("language") != "English" {
			t.Error("audio upload or source transcript changed")
		}
		_, _ = io.WriteString(w, `{"words":[{"text":"The","start_time":0.3,"end_time":0.5}]}`)
	}))
	defer server.Close()
	bundle := Bundle{EN: []Cue{
		{ID: 1, Start: 1000, End: 6000, Display: text},
		{ID: 2, Start: 7000, End: 10000, Display: "Short."},
		{ID: 3, Start: 11000, End: 15000, Display: text, MultiSpeaker: true},
	}}
	extractions := 0
	words, err := collectWordTimings(context.Background(), bundle, config.LLMConfig{EnChars: 22, WordAlignURL: server.URL}, nil, func(ctx context.Context, cue Cue) ([]byte, int, error) {
		extractions++
		if cue.ID != 1 {
			t.Errorf("extracted an unnecessary cue: %d", cue.ID)
		}
		return []byte("WAV audio bytes"), 700, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := WordTimings{1: {{Text: "The", StartMS: 1000, EndMS: 1200}}}
	if !reflect.DeepEqual(words, want) || extractions != 1 {
		t.Fatalf("words = %+v, extractions = %d", words, extractions)
	}
}

func TestWordAlignmentKeepsCompletedCuesOnServiceFailure(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			_, _ = io.WriteString(w, `{"words":[{"text":"The","start_time":0.3,"end_time":0.5}]}`)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	bundle := Bundle{}
	for i := 1; i <= 3; i++ {
		bundle.EN = append(bundle.EN, Cue{ID: i, Start: i * 10000, End: i*10000 + 5000, Display: "The first part and then the second part."})
	}
	words, err := collectWordTimings(context.Background(), bundle, config.LLMConfig{EnChars: 22, WordAlignURL: server.URL}, nil, func(ctx context.Context, cue Cue) ([]byte, int, error) {
		return []byte("WAV"), cue.Start - 300, nil
	})
	if err == nil || len(words) != 1 || len(words[1]) != 1 || requests != 2 {
		t.Fatalf("completed cues or early stop lost: words=%+v, requests=%d, error=%v", words, requests, err)
	}
}

func TestWordAlignmentCancellationAndDisabledPath(t *testing.T) {
	bundle := Bundle{EN: []Cue{{ID: 1, Start: 1000, End: 7000, Display: "A long sentence that needs a second fragment."}}}
	cfg := config.LLMConfig{EnChars: 22}
	if words, err := AlignWords(context.Background(), "/no/video/needed.mkv", bundle, cfg); err != nil || len(words) != 0 {
		t.Fatalf("disabled service extracted audio: words=%v, error=%v", words, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cfg.WordAlignURL = "http://unused.invalid"
	if _, err := AlignWords(ctx, "/no/video/needed.mkv", bundle, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation became a fallback: %v", err)
	}
}

func TestWordAlignmentRejectsInvalidResponseTimes(t *testing.T) {
	for _, payload := range []any{
		map[string]any{"text": "word", "start_time": -1, "end_time": 1},
		map[string]any{"text": "word", "start_time": 2, "end_time": 1},
		map[string]any{"text": "word", "start_time": 1, "end_time": 99},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"words": []any{payload}})
		}))
		_, err := requestWordTimings(context.Background(), http.DefaultClient, server.URL, "word", []byte("WAV"), 0)
		server.Close()
		if err == nil {
			t.Fatalf("accepted invalid model times: %v", payload)
		}
	}
}

func TestAudioCenterChannelSelection(t *testing.T) {
	for _, layout := range []string{"5.1(side)", "7.1(wide)", "3.0", "5 channels (FL+FR+FC+BL+BR)"} {
		if !hasCenterChannel(layout) {
			t.Errorf("center channel not detected: %s", layout)
		}
	}
	for _, layout := range []string{"stereo", "quad", "3.0(back)", "6.0(front)", "6.1(front)", ""} {
		if hasCenterChannel(layout) {
			t.Errorf("missing center channel was selected: %s", layout)
		}
	}
}

// word-align logs each request under its request_id. Forwarding the job's
// request ID lets those lines be found from the job that sent them.
func TestWordAlignmentForwardsRequestID(t *testing.T) {
	got := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("X-Request-ID")
		_ = json.NewEncoder(w).Encode(map[string]any{"words": []any{}})
	}))
	defer server.Close()

	ctx := logger.WithRequestID(context.Background(), "req-1")
	for _, c := range []context.Context{ctx, context.Background()} {
		if _, err := requestWordTimings(c, http.DefaultClient, server.URL, "word", []byte("WAV"), 0); err != nil {
			t.Fatalf("requestWordTimings: %v", err)
		}
	}
	if id := <-got; id != "req-1" {
		t.Errorf("X-Request-ID = %q, want req-1", id)
	}
	if id := <-got; id != "" {
		t.Errorf("X-Request-ID without a request = %q, want none", id)
	}
}

func TestWordAlignmentSelectAudioStream(t *testing.T) {
	if got := SelectWordAlignAudioStream(nil); got != nil {
		t.Fatalf("nil probe = %+v, want nil", got)
	}
	probe := &executor.FFProbeOutput{
		Streams: []executor.StreamInfo{
			{Index: 0, CodecType: "video", Width: 1920, Height: 1080},
			{Index: 1, CodecType: "audio", ChannelLayout: "stereo", Tags: map[string]string{"language": "jpn"}},
			{Index: 2, CodecType: "audio", ChannelLayout: "5.1(side)", Tags: map[string]string{"language": "eng"}},
		},
	}
	got := SelectWordAlignAudioStream(probe)
	if got == nil || got.Index != 2 || got.ChannelLayout != "5.1(side)" {
		t.Fatalf("SelectWordAlignAudioStream(english) = %+v, want stream 2", got)
	}

	fallbackProbe := &executor.FFProbeOutput{
		Streams: []executor.StreamInfo{
			{Index: 1, CodecType: "audio", ChannelLayout: "stereo", Tags: map[string]string{"language": "jpn"}},
			{Index: 2, CodecType: "audio", ChannelLayout: "5.1", Tags: map[string]string{"language": "fre"}},
		},
	}
	got = SelectWordAlignAudioStream(fallbackProbe)
	if got == nil || got.Index != 1 {
		t.Fatalf("SelectWordAlignAudioStream(fallback) = %+v, want stream 1", got)
	}
}

func TestWordAlignmentBatchedEndpoint(t *testing.T) {
	var batchCalls, singleCalls atomic.Int32
	var gotRequestID atomic.Value

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequestID.Store(r.Header.Get("X-Request-ID"))
		switch r.URL.Path {
		case "/align/batch":
			batchCalls.Add(1)
			var manifest struct {
				Items []struct {
					Text     string `json:"text"`
					Language string `json:"language"`
				} `json:"items"`
			}
			if err := json.Unmarshal([]byte(r.FormValue("manifest")), &manifest); err != nil {
				t.Errorf("decode manifest: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(manifest.Items) != 4 {
				t.Errorf("batch manifest len = %d, want 4", len(manifest.Items))
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			results := make([]map[string]any, len(manifest.Items))
			for i, item := range manifest.Items {
				if item.Language != "English" {
					t.Errorf("item %d language = %q, want English", i, item.Language)
				}
				file, header, err := r.FormFile(fmt.Sprintf("file_%d", i))
				if err != nil {
					t.Errorf("missing file_%d: %v", i, err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				wav, _ := io.ReadAll(file)
				_ = file.Close()
				wantName := fmt.Sprintf("clip_%d.wav", i)
				wantWAV := fmt.Sprintf("WAV-%d", i+1)
				if header.Filename != wantName || string(wav) != wantWAV {
					t.Errorf("file_%d = (%q, %q), want (%q, %q)", i, header.Filename, string(wav), wantName, wantWAV)
				}
				results[i] = map[string]any{
					"words": []map[string]any{
						{"text": fmt.Sprintf("w%d", i+1), "start_time": 0.3, "end_time": 0.6},
					},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
		case "/align":
			singleCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"words": []map[string]any{
					{"text": "w5", "start_time": 0.3, "end_time": 0.7},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	cues := make([]Cue, 5)
	for i := range cues {
		id := i + 1
		cues[i] = Cue{ID: id, Start: id * 10000, End: id*10000 + 5000, Display: fmt.Sprintf("Long cue number %d text.", id)}
	}
	ctx := logger.WithRequestID(context.Background(), "req-batch")
	words, err := collectWordTimingsBatched(ctx, cues, config.LLMConfig{WordAlignURL: server.URL}, func(_ context.Context, cue Cue) ([]byte, int, error) {
		return []byte(fmt.Sprintf("WAV-%d", cue.ID)), cue.Start - 300, nil
	}, 4)
	if err != nil {
		t.Fatalf("collectWordTimingsBatched: %v", err)
	}
	if batchCalls.Load() != 1 || singleCalls.Load() != 1 {
		t.Fatalf("batchCalls=%d singleCalls=%d, want 1/1", batchCalls.Load(), singleCalls.Load())
	}
	if got, _ := gotRequestID.Load().(string); got != "req-batch" {
		t.Fatalf("X-Request-ID = %q, want req-batch", got)
	}
	if len(words) != 5 {
		t.Fatalf("len(words) = %d, want 5", len(words))
	}
	for i := 1; i <= 4; i++ {
		want := []WordTiming{{Text: fmt.Sprintf("w%d", i), StartMS: i * 10000, EndMS: i*10000 + 300}}
		if !reflect.DeepEqual(words[i], want) {
			t.Fatalf("cue %d words = %+v, want %+v", i, words[i], want)
		}
	}
	want5 := []WordTiming{{Text: "w5", StartMS: 50000, EndMS: 50400}}
	if !reflect.DeepEqual(words[5], want5) {
		t.Fatalf("cue 5 words = %+v, want %+v", words[5], want5)
	}
}

func TestWordAlignmentBatch404FallsBackToSingle(t *testing.T) {
	var batchCalls, singleCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/align/batch":
			batchCalls.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/align":
			singleCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"words": []map[string]any{
					{"text": r.FormValue("text"), "start_time": 0.3, "end_time": 0.5},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	cues := make([]Cue, 6)
	for i := range cues {
		id := i + 1
		cues[i] = Cue{ID: id, Start: id * 10000, End: id*10000 + 5000, Display: fmt.Sprintf("cue-%d", id)}
	}
	words, err := collectWordTimingsBatched(context.Background(), cues, config.LLMConfig{WordAlignURL: server.URL}, func(_ context.Context, cue Cue) ([]byte, int, error) {
		return []byte("WAV"), cue.Start - 300, nil
	}, 4)
	if err != nil {
		t.Fatalf("collectWordTimingsBatched: %v", err)
	}
	if batchCalls.Load() != 1 || singleCalls.Load() != 6 {
		t.Fatalf("batchCalls=%d singleCalls=%d, want 1/6", batchCalls.Load(), singleCalls.Load())
	}
	if len(words) != 6 {
		t.Fatalf("len(words) = %d, want 6", len(words))
	}
	for _, cue := range cues {
		want := []WordTiming{{Text: cue.Display, StartMS: cue.Start, EndMS: cue.Start + 200}}
		if !reflect.DeepEqual(words[cue.ID], want) {
			t.Fatalf("cue %d words = %+v, want %+v", cue.ID, words[cue.ID], want)
		}
	}
}

func TestWordAlignmentBatchEarlyStopOnError(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := requests.Add(1)
		if call == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"words": []map[string]any{{"text": "a", "start_time": 0.3, "end_time": 0.5}}},
					{"words": []map[string]any{{"text": "b", "start_time": 0.3, "end_time": 0.5}}},
				},
			})
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	cues := make([]Cue, 6)
	for i := range cues {
		id := i + 1
		cues[i] = Cue{ID: id, Start: id * 10000, End: id*10000 + 5000, Display: fmt.Sprintf("cue-%d", id)}
	}
	words, err := collectWordTimingsBatched(context.Background(), cues, config.LLMConfig{WordAlignURL: server.URL}, func(_ context.Context, cue Cue) ([]byte, int, error) {
		return []byte("WAV"), cue.Start - 300, nil
	}, 2)
	if err == nil {
		t.Fatal("expected error on 503 batch failure")
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d, want 2 (early stop after failed batch)", requests.Load())
	}
	if len(words) != 2 || len(words[1]) != 1 || len(words[2]) != 1 {
		t.Fatalf("completed first batch lost: %+v", words)
	}
}

func TestWordAlignmentConcurrentExtractionOverlap(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var manifest struct {
			Items []struct {
				Text string `json:"text"`
			} `json:"items"`
		}
		_ = json.Unmarshal([]byte(r.FormValue("manifest")), &manifest)
		results := make([]map[string]any, len(manifest.Items))
		for i, item := range manifest.Items {
			results[i] = map[string]any{
				"words": []map[string]any{{"text": item.Text, "start_time": 0.3, "end_time": 0.5}},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer server.Close()

	cues := make([]Cue, 4)
	for i := range cues {
		id := i + 1
		cues[i] = Cue{ID: id, Start: id * 10000, End: id*10000 + 5000, Display: fmt.Sprintf("cue-%d", id)}
	}

	var mu sync.Mutex
	inFlight := 0
	maxInFlight := 0
	bothStarted := make(chan struct{})
	var closeOnce sync.Once

	words, err := collectWordTimingsBatched(context.Background(), cues, config.LLMConfig{WordAlignURL: server.URL}, func(ctx context.Context, cue Cue) ([]byte, int, error) {
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		if inFlight >= 2 {
			closeOnce.Do(func() { close(bothStarted) })
		}
		mu.Unlock()

		select {
		case <-bothStarted:
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-time.After(3 * time.Second):
			return nil, 0, errors.New("extractions did not overlap concurrently")
		}

		mu.Lock()
		inFlight--
		mu.Unlock()
		return []byte("WAV"), cue.Start - 300, nil
	}, 4)
	if err != nil {
		t.Fatalf("collectWordTimingsBatched: %v", err)
	}
	if maxInFlight < 2 || len(words) != 4 {
		t.Fatalf("maxInFlight=%d len(words)=%d, want >=2 / 4", maxInFlight, len(words))
	}
}

func TestWordAlignmentPersistentCacheHitAndInvalidation(t *testing.T) {
	dir := t.TempDir()
	videoPath := filepath.Join(dir, "Episode.mkv")
	if err := os.WriteFile(videoPath, []byte("video-bytes-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	baseTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(videoPath, baseTime, baseTime); err != nil {
		t.Fatal(err)
	}

	var httpCalls, extractCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"words": []map[string]any{{"text": "First", "start_time": 0.3, "end_time": 0.5}}},
				{"words": []map[string]any{{"text": "Second", "start_time": 0.3, "end_time": 0.6}}},
			},
		})
	}))
	defer server.Close()

	cfg := config.LLMConfig{
		WordAlignURL: server.URL,
		CacheEnabled: true,
		CacheDir:     t.TempDir(),
	}
	audio := &executor.StreamInfo{Index: 1, CodecType: "audio", ChannelLayout: "5.1(side)"}
	cues := []Cue{
		{ID: 1, Start: 1000, End: 5000, Display: "First long cue text."},
		{ID: 2, Start: 6000, End: 10000, Display: "Second long cue text."},
	}
	extract := func(_ context.Context, cue Cue) ([]byte, int, error) {
		extractCalls.Add(1)
		return []byte("WAV"), max(0, cue.Start-300), nil
	}

	// Run 1: cold miss -> extracts + HTTP + writes disk cache records.
	first, err := alignWordCuesWithCache(context.Background(), videoPath, cues, cfg, audio, extract, 4)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if httpCalls.Load() != 1 || extractCalls.Load() != 2 {
		t.Fatalf("run 1 calls: http=%d extract=%d, want 1/2", httpCalls.Load(), extractCalls.Load())
	}

	cacheFiles, err := filepath.Glob(filepath.Join(cfg.CacheDir, cacheNamespace, "word-*.json"))
	if err != nil || len(cacheFiles) != 2 {
		t.Fatalf("cache files = %v (err=%v), want 2", cacheFiles, err)
	}
	oldTouch := time.Now().Add(-24 * time.Hour).Truncate(time.Second)
	for _, p := range cacheFiles {
		if err := os.Chtimes(p, oldTouch, oldTouch); err != nil {
			t.Fatal(err)
		}
	}

	// Run 2: warm hit -> skips BOTH ffmpeg extraction and HTTP, touches cache files.
	second, err := alignWordCuesWithCache(context.Background(), videoPath, cues, cfg, audio, extract, 4)
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("cached timings = %+v, want %+v", second, first)
	}
	if httpCalls.Load() != 1 || extractCalls.Load() != 2 {
		t.Fatalf("run 2 did not skip extraction/HTTP: http=%d extract=%d", httpCalls.Load(), extractCalls.Load())
	}
	for _, p := range cacheFiles {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().After(oldTouch) {
			t.Fatalf("cache file %s mtime was not touched on hit", p)
		}
	}

	// Run 3: mtime change invalidates cache.
	newTime := baseTime.Add(time.Minute)
	if err := os.Chtimes(videoPath, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	if _, err := alignWordCuesWithCache(context.Background(), videoPath, cues, cfg, audio, extract, 4); err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if httpCalls.Load() != 2 || extractCalls.Load() != 4 {
		t.Fatalf("mtime change did not invalidate cache: http=%d extract=%d, want 2/4", httpCalls.Load(), extractCalls.Load())
	}

	// Run 4: size change (with same mtime) invalidates cache.
	if err := os.WriteFile(videoPath, []byte("video-bytes-v2-different-size"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(videoPath, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	if _, err := alignWordCuesWithCache(context.Background(), videoPath, cues, cfg, audio, extract, 4); err != nil {
		t.Fatalf("run 4: %v", err)
	}
	if httpCalls.Load() != 3 || extractCalls.Load() != 6 {
		t.Fatalf("size change did not invalidate cache: http=%d extract=%d, want 3/6", httpCalls.Load(), extractCalls.Load())
	}
}
