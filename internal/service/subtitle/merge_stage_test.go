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

func TestMergeStageAlreadyBilingualPathStylesOutput(t *testing.T) {
	dir := t.TempDir()
	subPath := filepath.Join(dir, "Episode.chs.srt")
	content := "1\n00:00:01,000 --> 00:00:03,000\n你好世界\nHello World\n\n"
	if err := os.WriteFile(subPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	style := config.ASSStyleConfig{
		Enabled: true, PlayResX: 1920, PlayResY: 1080,
		PrimaryFont: "TestZhFont", PrimarySize: 40, PrimaryColor: "&H00112233",
		SecondaryFont: "TestEnFont", SecondarySize: 24, SecondaryColor: "&H00445566",
		Outline: 2, OutlineColor: "&H01234567", Shadow: 3, BackColor: "&H07654321",
		MarginV: 20, MarginLeft: 50, MarginRight: 60, Alignment: 2,
		BorderStyle: 1, WrapStyle: "0", ScaleX: 100, Spacing: 1.5,
		LineHeightRatio: 1.2, BlockPadding: 10, CollisionGap: 8,
	}
	llm := &countingMerger{}
	stage := &MergeStageProcessor{
		dual:   NewDualLanguageProcessor(config.OpenCCConfig{Enabled: false}, style),
		merger: llm,
	}
	stage.dual.styleProbe = func(context.Context, string) (*executor.FFProbeOutput, error) {
		return &executor.FFProbeOutput{Streams: []executor.StreamInfo{
			{CodecType: "video", Width: 1920, Height: 1080},
		}}, nil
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
		t.Fatalf("styled already-bilingual path ran the LLM merger %d times", llm.calls)
	}
	data, err := os.ReadFile(pctx.MergedSubPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"PlayResX: 1920", "PlayResY: 1080",
		"Style: Default,TestZhFont,40,&H00112233,",
		"Style: Default_1,TestEnFont,24,&H00445566,",
		",2,50,60,20,1", "Default,,0,0,0,,你好世界", "Default_1,,0,0,0,,Hello World",
	} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("styled output missing %q:\n%s", want, data)
		}
	}

	// Disabled styling keeps the raw dual-language ASS untouched by applyStyle.
	dirst := t.TempDir()
	subPath2 := filepath.Join(dirst, "Episode.chs.srt")
	if err := os.WriteFile(subPath2, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	stage2 := &MergeStageProcessor{
		dual:   NewDualLanguageProcessor(config.OpenCCConfig{Enabled: false}, config.ASSStyleConfig{Enabled: false}),
		merger: &countingMerger{},
	}
	pctx2 := &ProcessingContext{
		VideoPath:        filepath.Join(dirst, "Episode.mkv"),
		ChineseSubPath:   subPath2,
		ChineseSubSource: ChineseSourceBazarr,
	}
	if err := stage2.Process(context.Background(), pctx2); err != nil {
		t.Fatalf("Process() error = %v", err)
	}
	raw, err := os.ReadFile(pctx2.MergedSubPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "TestZhFont") || !strings.Contains(string(raw), "PlayResX: 384") {
		t.Fatalf("disabled style still styled output:\n%s", raw)
	}
}
