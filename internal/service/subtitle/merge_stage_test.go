package subtitle

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fusionn/internal/config"
	"github.com/fusionn/internal/executor"
	"github.com/fusionn/internal/subtitlellm"
)

type countingMerger struct {
	calls int
	pctx  *ProcessingContext
}

func (m *countingMerger) Name() string                      { return ProcessorNameMerger }
func (m *countingMerger) ShouldRun(*ProcessingContext) bool { return true }
func (m *countingMerger) Process(_ context.Context, pctx *ProcessingContext) error {
	m.calls++
	m.pctx = pctx
	pctx.MergedSubPath = "/tmp/llm-merged.ass"
	return nil
}

func TestMergeStageRoutesAlreadyBilingualWithoutRunningLLM(t *testing.T) {
	dir := t.TempDir()
	subPath := filepath.Join(dir, "Episode.chs.srt")
	content := "1\n00:00:01,000 --> 00:00:03,000\n你好世界\nHello World\n\n"
	if err := os.WriteFile(subPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	llm := &countingMerger{}
	stage := &MergeStageProcessor{
		dual:   NewDualLanguageProcessor(config.OpenCCConfig{Enabled: false}, config.ASSStyleConfig{}),
		merger: llm,
	}
	pctx := &ProcessingContext{
		VideoPath:        filepath.Join(dir, "Episode.mkv"),
		ChineseSubPath:   subPath,
		ChineseSubSource: ChineseSourceBazarr,
	}
	if err := stage.Process(context.Background(), pctx); err != nil {
		t.Fatalf("Process() error = %v", err)
	}
	if llm.calls != 0 {
		t.Fatalf("already-bilingual path ran the LLM merger %d times", llm.calls)
	}
	if pctx.MergedSubPath == "" {
		t.Fatal("already-bilingual path did not write output")
	}
	data, err := os.ReadFile(pctx.MergedSubPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "你好世界") || !strings.Contains(string(data), "Hello World") {
		t.Fatalf("dual-language output missing text:\n%s", data)
	}
}

func TestMergeStageRoutesNotAlreadyBilingualToLLMOnce(t *testing.T) {
	dir := t.TempDir()
	subPath := filepath.Join(dir, "Episode.chs.srt")
	content := "1\n00:00:01,000 --> 00:00:03,000\n你好世界\n\n"
	if err := os.WriteFile(subPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	llm := &countingMerger{}
	stage := &MergeStageProcessor{
		dual:   NewDualLanguageProcessor(config.OpenCCConfig{Enabled: false}, config.ASSStyleConfig{}),
		merger: llm,
	}
	pctx := &ProcessingContext{
		VideoPath:        filepath.Join(dir, "Episode.mkv"),
		EnglishSubPath:   filepath.Join(dir, "Episode.eng.srt"),
		ChineseSubPath:   subPath,
		ChineseSubSource: ChineseSourceExtracted,
	}
	if err := stage.Process(context.Background(), pctx); err != nil {
		t.Fatalf("Process() error = %v", err)
	}
	if llm.calls != 1 {
		t.Fatalf("LLM merger calls = %d, want 1", llm.calls)
	}
	if llm.pctx != pctx || pctx.MergedSubPath != "/tmp/llm-merged.ass" {
		t.Fatalf("LLM merger did not receive the merge context")
	}
}

// TestMergeStageOutputUnchangedByBranch verifies the real LLM branch still
// produces the native rendered file (including header marker) through the
// final merge-stage processor.
func TestMergeStageOutputUnchangedByBranch(t *testing.T) {
	videoPath, enPath, zhPath := mergerFixture(t)
	merger := newLLMTestProcessor(t, llmMergerTestConfig(t, pairingHandler(t)))
	merger.probe = func(context.Context, string) (*executor.FFProbeOutput, error) { return nil, errProbeUnavailable }
	stage := &MergeStageProcessor{
		dual:   NewDualLanguageProcessor(config.OpenCCConfig{Enabled: false}, config.ASSStyleConfig{}),
		merger: merger,
	}
	pctx := &ProcessingContext{VideoPath: videoPath, EnglishSubPath: enPath, ChineseSubPath: zhPath}
	if err := stage.Process(context.Background(), pctx); err != nil {
		t.Fatalf("Process() error = %v", err)
	}
	data, err := os.ReadFile(pctx.MergedSubPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), subtitlellm.HeaderMarker) || !strings.Contains(string(data), "Style: Default,") {
		t.Fatalf("LLM output changed:\n%s", data)
	}
}
