package subtitle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fusionn/internal/client/bazarr"
	"github.com/fusionn/internal/config"
	"github.com/fusionn/internal/executor"
	"github.com/fusionn/internal/queue"
	"github.com/fusionn/internal/subtitlellm"
)

func newServiceForEngine(t *testing.T, subtitleCfg config.SubtitleConfig) *Service {
	t.Helper()
	mergeQueue := queue.NewMergeQueue(queue.Config{})
	service, err := NewService(&config.Config{Subtitle: subtitleCfg}, nil, mergeQueue, bazarr.NewClient("http://bazarr", "key", 1))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return service
}

func processorNames(pipeline *Pipeline) []string {
	names := make([]string, 0, len(pipeline.GetProcessors()))
	for _, proc := range pipeline.GetProcessors() {
		names = append(names, proc.Name())
	}
	return names
}

func hasProcessorName(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

func TestNewServiceLLMModeOmitsSDHProcessors(t *testing.T) {
	service := newServiceForEngine(t, config.SubtitleConfig{
		Engine:  config.EngineLLM,
		LLM:     config.LLMConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m"},
		DuoSubs: config.DuoSubsConfig{Mode: "http"}, // must not be initialized
	})
	names := processorNames(service.GetAnalyzePipeline())
	if hasProcessorName(names, ProcessorNameSDHFilter) {
		t.Fatalf("LLM mode must keep uncertain one-sided lines; analyze pipeline = %v", names)
	}
	if hasProcessorName(names, ProcessorNameBazarrSDHFilter) {
		t.Fatalf("LLM mode must not run Bazarr SDH filtering; analyze pipeline = %v", names)
	}

	mergeNames := processorNames(service.GetMergePipeline())
	if hasProcessorName(mergeNames, ProcessorNameConversion) {
		t.Fatalf("LLM mode converts inside the merger; merge pipeline = %v", mergeNames)
	}
	if !hasProcessorName(mergeNames, ProcessorNameMerger) || !hasProcessorName(mergeNames, ProcessorNameDualLanguage) {
		t.Fatalf("LLM merge pipeline = %v", mergeNames)
	}
}

func TestNewServiceDuoSubsModeKeepsSDHProcessors(t *testing.T) {
	service := newServiceForEngine(t, config.SubtitleConfig{
		Engine:  config.EngineDuoSubs,
		DuoSubs: config.DuoSubsConfig{Mode: "local"},
	})
	names := processorNames(service.GetAnalyzePipeline())
	for _, want := range []string{ProcessorNameSDHFilter, ProcessorNameBazarrSDHFilter} {
		if !hasProcessorName(names, want) {
			t.Fatalf("DuoSubs analyze pipeline missing %s: %v", want, names)
		}
	}
	mergeNames := processorNames(service.GetMergePipeline())
	if !hasProcessorName(mergeNames, ProcessorNameConversion) {
		t.Fatalf("DuoSubs merge pipeline missing conversion: %v", mergeNames)
	}
}

// The engine, the Bazarr client and the Redis client decide the pipeline
// topology. Every combination is pinned here in exact order, so a step added,
// dropped or reordered by accident fails.
func TestNewServicePipelineTopology(t *testing.T) {
	llmMerge := []string{
		ProcessorNameDualLanguage,
		ProcessorNameMerger,
		ProcessorNameStyle,
		ProcessorNameFontEmbedding,
		ProcessorNameOutput,
		ProcessorNameNotification,
		ProcessorNameCleanup,
	}
	duosubsMerge := []string{
		ProcessorNameDualLanguage,
		ProcessorNameConversion,
		ProcessorNameMerger,
		ProcessorNameStyle,
		ProcessorNameFontEmbedding,
		ProcessorNameOutput,
		ProcessorNameNotification,
		ProcessorNameCleanup,
	}

	llmCfg := config.SubtitleConfig{
		Engine: config.EngineLLM,
		LLM:    config.LLMConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m"},
	}
	duosubsCfg := config.SubtitleConfig{
		Engine:  config.EngineDuoSubs,
		DuoSubs: config.DuoSubsConfig{Mode: "local"},
	}
	unsetCfg := config.SubtitleConfig{DuoSubs: config.DuoSubsConfig{Mode: "local"}}

	tests := []struct {
		name        string
		subtitle    config.SubtitleConfig
		bazarr      bool
		redis       bool
		wantAnalyze []string
		wantMerge   []string
	}{
		{
			name:        "llm engine without clients",
			subtitle:    llmCfg,
			wantAnalyze: []string{ProcessorNameAnalyzer, ProcessorNameExtractor},
			wantMerge:   llmMerge,
		},
		{
			name:        "llm engine with redis",
			subtitle:    llmCfg,
			redis:       true,
			wantAnalyze: []string{ProcessorNameAnalyzer, ProcessorNameExtractor, ProcessorNameTranslationQueue},
			wantMerge:   llmMerge,
		},
		{
			name:        "llm engine with bazarr",
			subtitle:    llmCfg,
			bazarr:      true,
			wantAnalyze: []string{ProcessorNameAnalyzer, ProcessorNameExtractor, ProcessorNameBazarrSearch},
			wantMerge:   llmMerge,
		},
		{
			name:        "llm engine with bazarr and redis",
			subtitle:    llmCfg,
			bazarr:      true,
			redis:       true,
			wantAnalyze: []string{ProcessorNameAnalyzer, ProcessorNameExtractor, ProcessorNameBazarrSearch, ProcessorNameTranslationQueue},
			wantMerge:   llmMerge,
		},
		{
			name:        "duosubs engine without clients",
			subtitle:    duosubsCfg,
			wantAnalyze: []string{ProcessorNameAnalyzer, ProcessorNameExtractor, ProcessorNameSDHFilter},
			wantMerge:   duosubsMerge,
		},
		{
			name:        "duosubs engine with redis",
			subtitle:    duosubsCfg,
			redis:       true,
			wantAnalyze: []string{ProcessorNameAnalyzer, ProcessorNameExtractor, ProcessorNameSDHFilter, ProcessorNameTranslationQueue},
			wantMerge:   duosubsMerge,
		},
		{
			name:        "duosubs engine with bazarr",
			subtitle:    duosubsCfg,
			bazarr:      true,
			wantAnalyze: []string{ProcessorNameAnalyzer, ProcessorNameExtractor, ProcessorNameSDHFilter, ProcessorNameBazarrSearch, ProcessorNameBazarrSDHFilter},
			wantMerge:   duosubsMerge,
		},
		{
			name:     "duosubs engine with bazarr and redis",
			subtitle: duosubsCfg,
			bazarr:   true,
			redis:    true,
			wantAnalyze: []string{
				ProcessorNameAnalyzer, ProcessorNameExtractor, ProcessorNameSDHFilter,
				ProcessorNameBazarrSearch, ProcessorNameBazarrSDHFilter, ProcessorNameTranslationQueue,
			},
			wantMerge: duosubsMerge,
		},
		{
			name:        "unresolved engine without clients",
			subtitle:    unsetCfg,
			wantAnalyze: []string{ProcessorNameAnalyzer, ProcessorNameExtractor, ProcessorNameSDHFilter},
			wantMerge:   duosubsMerge,
		},
		{
			name:        "unresolved engine with redis",
			subtitle:    unsetCfg,
			redis:       true,
			wantAnalyze: []string{ProcessorNameAnalyzer, ProcessorNameExtractor, ProcessorNameSDHFilter, ProcessorNameTranslationQueue},
			wantMerge:   duosubsMerge,
		},
		{
			name:        "unresolved engine with bazarr",
			subtitle:    unsetCfg,
			bazarr:      true,
			wantAnalyze: []string{ProcessorNameAnalyzer, ProcessorNameExtractor, ProcessorNameSDHFilter, ProcessorNameBazarrSearch, ProcessorNameBazarrSDHFilter},
			wantMerge:   duosubsMerge,
		},
		{
			name:     "unresolved engine with bazarr and redis",
			subtitle: unsetCfg,
			bazarr:   true,
			redis:    true,
			wantAnalyze: []string{
				ProcessorNameAnalyzer, ProcessorNameExtractor, ProcessorNameSDHFilter,
				ProcessorNameBazarrSearch, ProcessorNameBazarrSDHFilter, ProcessorNameTranslationQueue,
			},
			wantMerge: duosubsMerge,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var bazarrClient *bazarr.Client
			if tt.bazarr {
				bazarrClient = bazarr.NewClient("http://bazarr", "key", 1)
			}
			var redisClient QueueClient
			if tt.redis {
				redisClient = &recordingQueueClient{}
			}

			service, err := NewService(
				&config.Config{Subtitle: tt.subtitle}, redisClient,
				queue.NewMergeQueue(queue.Config{}), bazarrClient)
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}

			if got := processorNames(service.GetAnalyzePipeline()); !slices.Equal(got, tt.wantAnalyze) {
				t.Errorf("analyze pipeline = %v, want %v", got, tt.wantAnalyze)
			}
			if got := processorNames(service.GetMergePipeline()); !slices.Equal(got, tt.wantMerge) {
				t.Errorf("merge pipeline = %v, want %v", got, tt.wantMerge)
			}
		})
	}
}

func TestNewServiceLLMModeAnalyzerPreservesNativeASS(t *testing.T) {
	service := newServiceForEngine(t, config.SubtitleConfig{
		Engine: config.EngineLLM,
		LLM:    config.LLMConfig{BaseURL: "http://127.0.0.1:1/v1", Model: "m"},
	})
	processor, ok := service.GetAnalyzePipeline().GetProcessors()[0].(*AnalyzerProcessor)
	if !ok {
		t.Fatal("first analyze processor is not the analyzer")
	}
	if !processor.analyzer.preserveNativeASS {
		t.Fatal("LLM mode did not enable native ASS preservation")
	}

	duo := newServiceForEngine(t, config.SubtitleConfig{
		Engine:  config.EngineDuoSubs,
		DuoSubs: config.DuoSubsConfig{Mode: "local"},
	})
	duoProcessor := duo.GetAnalyzePipeline().GetProcessors()[0].(*AnalyzerProcessor)
	if duoProcessor.analyzer.preserveNativeASS {
		t.Fatal("DuoSubs mode must keep SRT extraction")
	}
}

func TestAnalyzerExtractionModeSelection(t *testing.T) {
	var nativeCalls, srtCalls int
	originalNative, originalSRT := extractSubtitleNativeFunc, extractSubtitleFunc
	t.Cleanup(func() {
		extractSubtitleNativeFunc = originalNative
		extractSubtitleFunc = originalSRT
	})
	extractSubtitleNativeFunc = func(_ context.Context, _ string, _ int, outputPath string) error {
		nativeCalls++
		return os.WriteFile(outputPath, []byte("[Script Info]\n"), 0644)
	}
	extractSubtitleFunc = func(_ context.Context, _ string, _ int, outputPath string) error {
		srtCalls++
		return os.WriteFile(outputPath, []byte("1\n"), 0644)
	}

	dir := t.TempDir()
	videoPath := filepath.Join(dir, "Episode.mkv")
	if err := os.WriteFile(videoPath, []byte("video"), 0644); err != nil {
		t.Fatal(err)
	}
	result := func(codec string) *AnalysisResult {
		return &AnalysisResult{
			VideoPath:    videoPath,
			EnglishTrack: &Track{Index: 2, CodecName: codec},
			ChineseTrack: &Track{Index: 3, CodecName: codec},
		}
	}
	assertUniqueTemp := func(t *testing.T, path, suffix, ext string) {
		t.Helper()
		base := filepath.Base(path)
		wantSuffix := "." + suffix + "." + ext
		if !strings.HasPrefix(base, ".fusionn-extract-Episode-") || !strings.HasSuffix(base, wantSuffix) {
			t.Fatalf("extraction path %q does not match .fusionn-extract-Episode-*%s", base, wantSuffix)
		}
		if filepath.Dir(path) != dir {
			t.Fatalf("extraction path %q is outside the media dir %q", path, dir)
		}
	}

	analyzer := NewAnalyzer(nil, nil, nil, nil)
	analyzer.SetPreserveNativeASS(true)
	analysis := result("ass")
	if err := analyzer.ExtractSubtitles(context.Background(), analysis); err != nil {
		t.Fatalf("ExtractSubtitles: %v", err)
	}
	if nativeCalls != 2 || srtCalls != 0 {
		t.Fatalf("native=%d srt=%d, want 2/0", nativeCalls, srtCalls)
	}
	assertUniqueTemp(t, analysis.EnglishTrack.ExtractedPath, "eng", "ass")
	assertUniqueTemp(t, analysis.ChineseTrack.ExtractedPath, "chs", "ass")
	if analysis.EnglishTrack.ExtractedPath == analysis.ChineseTrack.ExtractedPath {
		t.Fatal("English and Chinese extraction paths are not unique")
	}

	// SRT streams still transcode in LLM mode.
	analysis = result("subrip")
	if err := analyzer.ExtractSubtitles(context.Background(), analysis); err != nil {
		t.Fatalf("ExtractSubtitles: %v", err)
	}
	if nativeCalls != 2 || srtCalls != 2 {
		t.Fatalf("native=%d srt=%d, want 2/2", nativeCalls, srtCalls)
	}
	assertUniqueTemp(t, analysis.EnglishTrack.ExtractedPath, "eng", "srt")
	assertUniqueTemp(t, analysis.ChineseTrack.ExtractedPath, "chs", "srt")

	// DuoSubs mode keeps deterministic sidecar names and SRT extraction.
	analysis = result("ass")
	duoAnalyzer := NewAnalyzer(nil, nil, nil, nil)
	if err := duoAnalyzer.ExtractSubtitles(context.Background(), analysis); err != nil {
		t.Fatalf("ExtractSubtitles: %v", err)
	}
	if nativeCalls != 2 || srtCalls != 4 {
		t.Fatalf("native=%d srt=%d, want 2/4", nativeCalls, srtCalls)
	}
	if analysis.EnglishTrack.ExtractedPath != filepath.Join(dir, "Episode.eng.srt") {
		t.Fatalf("duo extraction path = %q, want deterministic sidecar", analysis.EnglishTrack.ExtractedPath)
	}
	if analysis.ChineseTrack.ExtractedPath != filepath.Join(dir, "Episode.chs.srt") {
		t.Fatalf("duo extraction path = %q, want deterministic sidecar", analysis.ChineseTrack.ExtractedPath)
	}
}

// TestAnalyzerLLMExtractionNeverTouchesExistingSidecars verifies the unique
// temp extraction paths even when every conventional sidecar name is taken.
func TestAnalyzerLLMExtractionNeverTouchesExistingSidecars(t *testing.T) {
	dir := t.TempDir()
	videoPath := filepath.Join(dir, "Episode.mkv")
	if err := os.WriteFile(videoPath, []byte("video"), 0644); err != nil {
		t.Fatal(err)
	}
	sidecars := map[string]string{
		"Episode.eng.srt": "original eng srt",
		"Episode.chs.srt": "original chs srt",
		"Episode.eng.ass": "original eng ass",
		"Episode.chs.ass": "original chs ass",
	}
	for name, content := range sidecars {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	originalNative, originalSRT := extractSubtitleNativeFunc, extractSubtitleFunc
	t.Cleanup(func() {
		extractSubtitleNativeFunc = originalNative
		extractSubtitleFunc = originalSRT
	})
	extractSubtitleNativeFunc = func(_ context.Context, _ string, _ int, outputPath string) error {
		return os.WriteFile(outputPath, []byte("[Script Info]\n"), 0644)
	}
	extractSubtitleFunc = func(_ context.Context, _ string, _ int, outputPath string) error {
		return os.WriteFile(outputPath, []byte("1\n"), 0644)
	}

	analyzer := NewAnalyzer(nil, nil, nil, nil)
	analyzer.SetPreserveNativeASS(true)
	for run := 0; run < 2; run++ {
		analysis := &AnalysisResult{
			VideoPath:    videoPath,
			EnglishTrack: &Track{Index: 2, CodecName: "ass"},
			ChineseTrack: &Track{Index: 3, CodecName: "ass"},
		}
		if err := analyzer.ExtractSubtitles(context.Background(), analysis); err != nil {
			t.Fatalf("run %d ExtractSubtitles: %v", run, err)
		}
		for _, path := range []string{analysis.EnglishTrack.ExtractedPath, analysis.ChineseTrack.ExtractedPath} {
			if _, exists := sidecars[filepath.Base(path)]; exists {
				t.Fatalf("run %d reused sidecar name %q", run, filepath.Base(path))
			}
		}
		if analysis.EnglishTrack.ExtractedPath == analysis.ChineseTrack.ExtractedPath {
			t.Fatal("English and Chinese paths collide within a run")
		}
		// Cleanup removes exactly the paths handed to it; no directory leftovers.
		analyzer.Cleanup(analysis)
	}
	for name, content := range sidecars {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("existing sidecar %s was removed: %v", name, err)
		}
		if string(data) != content {
			t.Fatalf("existing sidecar %s was modified: %q", name, data)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".fusionn-extract-") {
			t.Fatalf("leftover extraction temp file %q", entry.Name())
		}
	}
}

// TestAnalyzerLLMExtractionFailureLeavesNoTempFiles verifies a failed
// extraction removes its reserved path and does not disturb existing files.
func TestAnalyzerLLMExtractionFailureLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	videoPath := filepath.Join(dir, "Episode.mkv")
	if err := os.WriteFile(videoPath, []byte("video"), 0644); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(dir, "Episode.chs.srt")
	if err := os.WriteFile(existing, []byte("keep me"), 0644); err != nil {
		t.Fatal(err)
	}

	originalNative, originalSRT := extractSubtitleNativeFunc, extractSubtitleFunc
	t.Cleanup(func() {
		extractSubtitleNativeFunc = originalNative
		extractSubtitleFunc = originalSRT
	})
	// The Chinese (stream 3) extraction fails after the English one succeeded.
	extractSubtitleNativeFunc = func(_ context.Context, _ string, streamIndex int, outputPath string) error {
		if streamIndex == 3 {
			return errors.New("simulated extraction failure")
		}
		return os.WriteFile(outputPath, []byte("[Script Info]\n"), 0644)
	}
	extractSubtitleFunc = func(_ context.Context, _ string, _ int, outputPath string) error {
		return os.WriteFile(outputPath, []byte("1\n"), 0644)
	}

	analyzer := NewAnalyzer(nil, nil, nil, nil)
	analyzer.SetPreserveNativeASS(true)
	analysis := &AnalysisResult{
		VideoPath:    videoPath,
		EnglishTrack: &Track{Index: 2, CodecName: "ass"},
		ChineseTrack: &Track{Index: 3, CodecName: "ass"},
	}
	err := analyzer.ExtractSubtitles(context.Background(), analysis)
	if err == nil || !strings.Contains(err.Error(), "failed to extract Chinese subtitle") {
		t.Fatalf("ExtractSubtitles() error = %v, want Chinese extraction failure", err)
	}
	if analysis.EnglishTrack.ExtractedPath != "" {
		t.Fatalf("failed run kept English temp path %q", analysis.EnglishTrack.ExtractedPath)
	}
	data, err := os.ReadFile(existing)
	if err != nil || string(data) != "keep me" {
		t.Fatalf("existing sidecar touched: err=%v data=%q", err, data)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".fusionn-extract-") {
			t.Fatalf("failed extraction left temp file %q", entry.Name())
		}
	}
}

func TestLLMMergerCreatesAndUsesPrivateConversionCopy(t *testing.T) {
	videoPath, enPath, _ := mergerFixture(t)
	// Write Traditional Chinese text so the conversion is observable.
	zhPath := writeSubtitleFixture(t, filepath.Dir(videoPath), "Episode.chs.srt", srtFixture(
		[2]string{"00:00:01,000 --> 00:00:03,000", "你好"},
		[2]string{"00:00:04,000 --> 00:00:06,000", "三天後"},
	))
	original, err := os.ReadFile(zhPath)
	if err != nil {
		t.Fatal(err)
	}

	processor := newLLMTestProcessor(t, llmMergerTestConfig(t, pairingHandler(t)))
	processor.probe = func(context.Context, string) (*executor.FFProbeOutput, error) { return nil, errProbeUnavailable }
	processor.openccConfig = config.OpenCCConfig{Enabled: true, Config: "t2s.json"}
	processor.convertOpenCC = func(_ context.Context, inputPath, outputPath, _ string) error {
		data, err := os.ReadFile(inputPath)
		if err != nil {
			return err
		}
		return os.WriteFile(outputPath, []byte(strings.ReplaceAll(string(data), "後", "后")), 0644)
	}

	pctx := &ProcessingContext{
		VideoPath: videoPath, EnglishSubPath: enPath, ChineseSubPath: zhPath,
		NeedsConversion: true, Metadata: map[string]interface{}{},
	}
	if err := processor.Process(context.Background(), pctx); err != nil {
		t.Fatalf("Process() error = %v", err)
	}
	after, err := os.ReadFile(zhPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(original) {
		t.Fatal("original Chinese subtitle was modified")
	}
	convertedPath := filepath.Join(pctx.TempMergeDir, "zh.converted.srt")
	if _, err := os.Stat(convertedPath); err != nil {
		t.Fatalf("private conversion copy missing: %v", err)
	}
	content, err := os.ReadFile(pctx.MergedSubPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "三天后") || strings.Contains(string(content), "三天後") {
		t.Fatalf("converted text not rendered:\n%s", content)
	}
}

func TestAnalyzerBatchExtractionSinglePassSuccess(t *testing.T) {
	originalBatch := extractSubtitlesBatchFunc
	t.Cleanup(func() {
		extractSubtitlesBatchFunc = originalBatch
	})

	var calls int
	var gotTracks []executor.SubtitleExtraction
	extractSubtitlesBatchFunc = func(_ context.Context, _ string, tracks []executor.SubtitleExtraction) error {
		calls++
		gotTracks = append([]executor.SubtitleExtraction(nil), tracks...)
		for _, tr := range tracks {
			if err := os.WriteFile(tr.OutputPath, []byte("extracted"), 0o644); err != nil {
				return err
			}
		}
		return nil
	}

	dir := t.TempDir()
	videoPath := filepath.Join(dir, "Episode.mkv")
	if err := os.WriteFile(videoPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}

	// LLM mode with mixed ASS + SubRip extracts both tracks in a single batch call.
	analyzer := NewAnalyzer(nil, nil, nil, nil)
	analyzer.SetPreserveNativeASS(true)
	analysis := &AnalysisResult{
		VideoPath:    videoPath,
		EnglishTrack: &Track{Index: 2, CodecName: "ass"},
		ChineseTrack: &Track{Index: 3, CodecName: "subrip"},
	}
	if err := analyzer.ExtractSubtitles(context.Background(), analysis); err != nil {
		t.Fatalf("ExtractSubtitles(LLM): %v", err)
	}
	if calls != 1 || len(gotTracks) != 2 {
		t.Fatalf("batch calls=%d tracks=%d, want 1/2", calls, len(gotTracks))
	}
	if gotTracks[0].StreamIndex != 2 || gotTracks[0].Codec != "copy" || !strings.HasSuffix(gotTracks[0].OutputPath, ".eng.ass") {
		t.Fatalf("eng batch track = %+v", gotTracks[0])
	}
	if gotTracks[1].StreamIndex != 3 || gotTracks[1].Codec != "srt" || !strings.HasSuffix(gotTracks[1].OutputPath, ".chs.srt") {
		t.Fatalf("chs batch track = %+v", gotTracks[1])
	}
	if analysis.EnglishTrack.ExtractedPath != gotTracks[0].OutputPath || analysis.ChineseTrack.ExtractedPath != gotTracks[1].OutputPath {
		t.Fatalf("extracted paths not set on tracks: eng=%q chs=%q", analysis.EnglishTrack.ExtractedPath, analysis.ChineseTrack.ExtractedPath)
	}

	// DuoSubs mode uses deterministic sidecar paths and SRT codecs in one batch call.
	duo := NewAnalyzer(nil, nil, nil, nil)
	duoAnalysis := &AnalysisResult{
		VideoPath:    videoPath,
		EnglishTrack: &Track{Index: 2, CodecName: "ass"},
		ChineseTrack: &Track{Index: 3, CodecName: "ass"},
	}
	if err := duo.ExtractSubtitles(context.Background(), duoAnalysis); err != nil {
		t.Fatalf("ExtractSubtitles(DuoSubs): %v", err)
	}
	if calls != 2 || len(gotTracks) != 2 {
		t.Fatalf("batch calls=%d tracks=%d, want 2/2", calls, len(gotTracks))
	}
	if gotTracks[0].Codec != "srt" || gotTracks[0].OutputPath != filepath.Join(dir, "Episode.eng.srt") {
		t.Fatalf("duo eng batch track = %+v", gotTracks[0])
	}
	if gotTracks[1].Codec != "srt" || gotTracks[1].OutputPath != filepath.Join(dir, "Episode.chs.srt") {
		t.Fatalf("duo chs batch track = %+v", gotTracks[1])
	}
}

func TestAnalyzerBatchExtractionFailureCleansUpTempFiles(t *testing.T) {
	originalBatch := extractSubtitlesBatchFunc
	t.Cleanup(func() {
		extractSubtitlesBatchFunc = originalBatch
	})

	dir := t.TempDir()
	videoPath := filepath.Join(dir, "Episode.mkv")
	if err := os.WriteFile(videoPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(dir, "Episode.eng.srt")
	if err := os.WriteFile(existing, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}

	extractSubtitlesBatchFunc = func(_ context.Context, _ string, tracks []executor.SubtitleExtraction) error {
		// Simulate partial output written before ffmpeg exits with an error.
		if len(tracks) > 0 {
			_ = os.WriteFile(tracks[0].OutputPath, []byte("partial"), 0o644)
		}
		return errors.New("simulated batch ffmpeg failure")
	}

	analyzer := NewAnalyzer(nil, nil, nil, nil)
	analyzer.SetPreserveNativeASS(true)
	analysis := &AnalysisResult{
		VideoPath:    videoPath,
		EnglishTrack: &Track{Index: 2, CodecName: "ass"},
		ChineseTrack: &Track{Index: 3, CodecName: "ass"},
	}
	err := analyzer.ExtractSubtitles(context.Background(), analysis)
	if err == nil || !strings.Contains(err.Error(), "failed to extract subtitles") {
		t.Fatalf("ExtractSubtitles() error = %v, want batch failure", err)
	}
	if analysis.EnglishTrack.ExtractedPath != "" || analysis.ChineseTrack.ExtractedPath != "" {
		t.Fatalf("failed batch left ExtractedPath set: eng=%q chs=%q", analysis.EnglishTrack.ExtractedPath, analysis.ChineseTrack.ExtractedPath)
	}
	data, err := os.ReadFile(existing)
	if err != nil || string(data) != "keep me" {
		t.Fatalf("existing sidecar touched: err=%v data=%q", err, data)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".fusionn-extract-") {
			t.Fatalf("failed batch extraction left temp file %q", entry.Name())
		}
	}
}

func TestMergeJobProbeRoundTrip(t *testing.T) {
	pctx := &ProcessingContext{
		JobID:     "job-probe",
		VideoPath: "/media/Show.mkv",
		Analysis: &AnalysisResult{
			ProbeOutput: &executor.FFProbeOutput{
				Streams: []executor.StreamInfo{
					{Index: 0, CodecType: "video", Width: 640, Height: 480, Disposition: map[string]int{"attached_pic": 1}},
					{Index: 1, CodecType: "video", Width: 1920, Height: 800},
					{Index: 2, CodecType: "audio", ChannelLayout: "stereo", Tags: map[string]string{"language": "jpn"}},
					{Index: 3, CodecType: "audio", ChannelLayout: "5.1(side)", Tags: map[string]string{"language": "eng"}},
				},
			},
		},
	}

	job := newMergeJob(pctx, "req-probe")
	if !job.HasProbe || job.VideoWidth != 1920 || job.VideoHeight != 800 || !job.HasAudioStream || job.AudioStreamIndex != 3 || job.AudioChannelLayout != "5.1(side)" {
		t.Fatalf("unexpected job probe fields: %+v", job)
	}

	rebuilt := newMergeProcessingContext(job)
	if rebuilt.ProbeOutput == nil {
		t.Fatal("rebuilt ProbeOutput is nil")
	}
	w, h, ok := videoDimensions(rebuilt.ProbeOutput)
	if !ok || w != 1920 || h != 800 {
		t.Fatalf("rebuilt dimensions = (%d, %d, %v), want (1920, 800, true)", w, h, ok)
	}
	audio := subtitlellm.SelectWordAlignAudioStream(rebuilt.ProbeOutput)
	if audio == nil || audio.Index != 3 || audio.ChannelLayout != "5.1(side)" {
		t.Fatalf("rebuilt audio stream = %+v, want index 3 / 5.1(side)", audio)
	}

	noProbe := newMergeProcessingContext(&queue.MergeJob{JobID: "job-no-probe"})
	if noProbe.ProbeOutput != nil {
		t.Fatalf("expected nil ProbeOutput when HasProbe is false, got %+v", noProbe.ProbeOutput)
	}
}

var errProbeUnavailable = &probeError{}

type probeError struct{}

func (*probeError) Error() string { return "ffprobe unavailable" }
