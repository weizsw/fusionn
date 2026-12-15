package subtitle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fusionn/internal/config"
	"github.com/fusionn/internal/executor"
	"github.com/fusionn/internal/subtitlellm"
	"github.com/fusionn/pkg/logger"
)

const (
	// llmMergedFileName is the renderer output inside the isolated merge directory.
	llmMergedFileName = "bilingual.ass"
	// llmArtifactDirName groups persisted alignment diagnostics under the
	// persistent cache dir or the isolated merge dir.
	llmArtifactDirName = "llm-alignment"
)

// MergerProcessor merges English and Chinese subtitles with the configured
// engine: the legacy DuoSubs aligner or the native ID-mapping LLM renderer.
type MergerProcessor struct {
	engine          string
	duosubsExecutor *executor.DuoSubsConfig
	llmEngine       *subtitlellm.Engine
	llmConfig       config.LLMConfig
	styleConfig     config.ASSStyleConfig
	openccConfig    config.OpenCCConfig
	convertOpenCC   func(ctx context.Context, inputPath, outputPath, configName string) error
	probe           func(context.Context, string) (*executor.FFProbeOutput, error)
	alignWords      func(ctx context.Context, videoPath string, cues []subtitlellm.Cue, cfg config.LLMConfig, probe *executor.FFProbeOutput) (subtitlellm.WordTimings, error)
}

// NewMergerProcessor creates a legacy DuoSubs merger processor.
func NewMergerProcessor(cfg config.DuoSubsConfig) (*MergerProcessor, error) {
	return NewConfiguredMergerProcessor(config.SubtitleConfig{
		Engine:  config.EngineDuoSubs,
		DuoSubs: cfg,
	})
}

// NewConfiguredMergerProcessor creates the merger selected by
// subtitle.engine. Only the selected engine's dependency is initialized: a
// selected LLM engine never constructs the DuoSubs executor, and a selected
// DuoSubs engine never constructs the LLM engine.
func NewConfiguredMergerProcessor(cfg config.SubtitleConfig) (*MergerProcessor, error) {
	engine := config.EffectiveEngine(cfg.Engine)

	switch engine {
	case config.EngineDuoSubs:
		execCfg := executor.DuoSubsConfig{
			Mode:                executor.DuoSubsMode(cfg.DuoSubs.Mode),
			Model:               cfg.DuoSubs.Model,
			Device:              cfg.DuoSubs.Device,
			Timeout:             time.Duration(cfg.DuoSubs.TimeoutMinutes) * time.Minute,
			HTTPURL:             cfg.DuoSubs.HTTPURL,
			HTTPContainerPrefix: cfg.DuoSubs.HTTPContainerPrefix,
			HTTPHostPrefix:      cfg.DuoSubs.HTTPHostPrefix,
		}

		duosubsExec, err := executor.NewDuoSubsExecutor(execCfg)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize duosubs executor: %w", err)
		}
		return &MergerProcessor{
			engine:          config.EngineDuoSubs,
			duosubsExecutor: duosubsExec,
		}, nil

	case config.EngineLLM:
		return &MergerProcessor{
			engine:        config.EngineLLM,
			llmEngine:     subtitlellm.NewEngine(),
			llmConfig:     cfg.LLM,
			styleConfig:   cfg.ASSStyle,
			openccConfig:  cfg.OpenCC,
			convertOpenCC: executor.ConvertOpenCC,
			probe:         executor.FFProbe,
			alignWords:    subtitlellm.AlignWordCuesWithProbe,
		}, nil

	default:
		return nil, fmt.Errorf("unsupported subtitle merge engine %q", cfg.Engine)
	}
}

// Name returns the processor name.
func (p *MergerProcessor) Name() string {
	return ProcessorNameMerger
}

// ShouldRun determines if merging should run.
func (p *MergerProcessor) ShouldRun(pctx *ProcessingContext) bool {
	return pctx.MergedSubPath == "" && pctx.EnglishSubPath != "" && pctx.ChineseSubPath != ""
}

// Process merges English and Chinese subtitles with the selected engine.
func (p *MergerProcessor) Process(ctx context.Context, pctx *ProcessingContext) error {
	if p.engine == config.EngineLLM {
		return p.processLLM(ctx, pctx)
	}
	return p.processDuoSubs(ctx, pctx)
}

// processDuoSubs keeps the legacy DuoSubs pipeline unchanged.
func (p *MergerProcessor) processDuoSubs(ctx context.Context, pctx *ProcessingContext) error {
	log := logger.Component("merger")
	log.Info(ctx, "merge_started", "Merging English + Chinese subtitles", zap.String("engine", "duosubs"))

	outputDir, err := createMergeDir(pctx.VideoPath)
	if err != nil {
		return err
	}
	pctx.TempMergeDir = outputDir

	// Run DuoSubs - it will extract and return the path to the combined ASS file
	mergedPath, err := executor.MergeDuoSubs(ctx, pctx.ChineseSubPath, pctx.EnglishSubPath, outputDir, *p.duosubsExecutor)
	if err != nil {
		return fmt.Errorf("duosubs merge failed: %w", err)
	}

	pctx.MergedSubPath = mergedPath

	log.Info(ctx, "merge_completed", "Merge completed", zap.String("path", mergedPath))
	return nil
}

// processLLM loads the immutable source bundle, aligns it by ID, renders the
// bilingual ASS locally, and persists the audit trail. Subtitle text never
// comes from model output.
func (p *MergerProcessor) processLLM(ctx context.Context, pctx *ProcessingContext) error {
	log := logger.Component("merger")
	mode := "llm"
	if pctx.ChineseSubSource == ChineseSourceTranslated {
		mode = "translated"
	}
	log.Info(ctx, "merge_started", "Merging English + Chinese subtitles",
		zap.String("engine", "llm"), zap.String("mode", mode))

	if err := ctx.Err(); err != nil {
		return err
	}

	// Cache maintenance runs before alignment and never fails the merge.
	maybePruneLLMCache(ctx, p.llmConfig)

	outputDir := mergeDirPath(pctx.VideoPath)
	pctx.TempMergeDir = outputDir

	// Load the source bundle before alignment. A Traditional Chinese track is
	// converted on a private copy first so the immutable bundle, the mapping
	// fingerprint and the cache key all describe the exact text being rendered.
	enPath, zhPath := pctx.EnglishSubPath, pctx.ChineseSubPath
	var bundle subtitlellm.Bundle
	var bundleLoaded bool
	if pctx.NeedsConversion {
		convertedZh, convertedBundle, err := p.convertChineseFile(ctx, enPath, zhPath, outputDir)
		if err != nil {
			return err
		}
		if convertedZh != "" {
			zhPath = convertedZh
			pctx.ConversionApplied = true
			if convertedBundle != nil {
				bundle = *convertedBundle
				bundleLoaded = true
			}
		}
	}
	if !bundleLoaded {
		var err error
		bundle, err = subtitlellm.LoadSources(enPath, zhPath)
		if err != nil {
			return fmt.Errorf("load subtitle sources: %w", err)
		}
	}
	if bundle.ZHShiftMS != 0 {
		log.Info(ctx, "timing_shifted", "Shifted Chinese subtitles to match English timing",
			zap.Int("shift_ms", bundle.ZHShiftMS))
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	type wordAlignResult struct {
		words subtitlellm.WordTimings
		err   error
	}
	var (
		probeOut   *executor.FFProbeOutput
		probeErr   error
		probed     bool
		baseCueIDs map[int]struct{}
		wordDone   chan wordAlignResult
		cancelWord context.CancelFunc
		wordWaited bool
	)
	defer func() {
		if wordDone != nil && !wordWaited {
			<-wordDone
		}
	}()

	if pctx.ChineseSubSource != ChineseSourceTranslated && p.llmConfig.WordAlignURL != "" && pctx.VideoPath != "" {
		baseCues := subtitlellm.WordAlignmentCues(bundle, p.llmConfig)
		if len(baseCues) > 0 {
			probeOut, probeErr = p.probeVideo(ctx, pctx)
			probed = true
			if err := ctx.Err(); err != nil {
				return err
			}
			if probeErr == nil {
				baseCueIDs = make(map[int]struct{}, len(baseCues))
				for _, cue := range baseCues {
					baseCueIDs[cue.ID] = struct{}{}
				}
				var wordCtx context.Context
				wordCtx, cancelWord = context.WithCancel(ctx)
				defer cancelWord()
				wordDone = make(chan wordAlignResult, 1)
				go func() {
					w, e := p.runAlignWords(wordCtx, pctx.VideoPath, baseCues, p.llmConfig, probeOut)
					wordDone <- wordAlignResult{words: w, err: e}
				}()
			}
		}
	}

	// Alignment, cache keys and rendering all describe the same bundle. A
	// precomputed MappingPath is verified against this text, so an imported
	// mapping for a different (for example unconverted) track is rejected
	// rather than silently mixed with converted Chinese text.
	var mapping subtitlellm.Mapping
	var audit subtitlellm.Audit
	var alignErr error
	if pctx.ChineseSubSource == ChineseSourceTranslated {
		mapping, audit, alignErr = subtitlellm.AlignTranslated(bundle)
		if alignErr != nil {
			return fmt.Errorf("translated subtitle mapping failed: %w", alignErr)
		}
	} else {
		mapping, audit, alignErr = p.llmEngine.Align(ctx, bundle, p.llmConfig)
	}
	if alignErr != nil && cancelWord != nil {
		cancelWord()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := p.persistLLMArtifacts(ctx, outputDir, bundle, mapping, audit); err != nil {
		return fmt.Errorf("persist alignment artifacts: %w", err)
	}
	p.logLLMAudit(ctx, audit)

	if alignErr != nil {
		if errors.Is(alignErr, context.Canceled) || errors.Is(alignErr, context.DeadlineExceeded) {
			return alignErr
		}
		return fmt.Errorf("llm alignment failed: %w", alignErr)
	}
	if len(audit.FailedWindows) > 0 {
		log.Warn(ctx, "alignment_degraded", "LLM alignment partially failed, fell back to timing-based pairing",
			zap.Int("failed_windows", len(audit.FailedWindows)))
	}
	// Context cancellation can race a fully cached alignment; never render
	// after the caller has cancelled the job.
	if err := ctx.Err(); err != nil {
		return err
	}

	if !probed {
		probeOut, probeErr = p.probeVideo(ctx, pctx)
		probed = true
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	width, height := p.dimensionsFromProbe(ctx, pctx, probeOut, probeErr)

	// Screen plans known from the mapping tell the aligner which English cues it
	// must time at word level, because the renderer cuts inside them.
	var words subtitlellm.WordTimings
	var wordErr error
	if wordDone != nil {
		baseRes := <-wordDone
		wordWaited = true
		cancelWord()
		if err := ctx.Err(); err != nil {
			return err
		}
		words, wordErr = baseRes.words, baseRes.err
		if wordErr == nil {
			allCues := subtitlellm.WordAlignmentCuesFor(bundle, p.llmConfig, mapping.ScreenPlans)
			var deltaCues []subtitlellm.Cue
			for _, cue := range allCues {
				if _, seen := baseCueIDs[cue.ID]; !seen {
					deltaCues = append(deltaCues, cue)
				}
			}
			if len(deltaCues) > 0 {
				deltaWords, deltaErr := p.runAlignWords(ctx, pctx.VideoPath, deltaCues, p.llmConfig, probeOut)
				if err := ctx.Err(); err != nil {
					return err
				}
				if len(deltaWords) > 0 {
					if words == nil {
						words = make(subtitlellm.WordTimings, len(deltaWords))
					}
					for id, wt := range deltaWords {
						words[id] = wt
					}
				}
				if deltaErr != nil {
					wordErr = deltaErr
				}
			}
		}
	} else if p.llmConfig.WordAlignURL != "" && pctx.VideoPath != "" {
		allCues := subtitlellm.WordAlignmentCuesFor(bundle, p.llmConfig, mapping.ScreenPlans)
		if len(allCues) > 0 {
			if probeErr != nil {
				wordErr = fmt.Errorf("probe audio for word alignment: %w", probeErr)
			} else {
				words, wordErr = p.runAlignWords(ctx, pctx.VideoPath, allCues, p.llmConfig, probeOut)
				if err := ctx.Err(); err != nil {
					return err
				}
			}
		}
	}
	if wordErr != nil {
		log.Warn(ctx, "word_alignment_stopped", "Word alignment stopped, remaining cues use proportional timing", zap.Error(wordErr))
	}
	if len(words) > 0 {
		log.Debug(ctx, "word_timestamps_received", "Received word timestamps for long English cues", zap.Int("cues", len(words)))
	}
	rendered, planAudit, err := subtitlellm.RenderWithScreenPlans(bundle, mapping, p.llmConfig, p.styleConfig, width, height, words)
	if err != nil {
		return fmt.Errorf("render bilingual subtitles: %w", err)
	}
	// The alignment audit was persisted before rendering; the renderer only
	// learns which plans it rejects, so its statistics complete the record.
	if planAudit != nil {
		audit.ScreenPlans = subtitlellm.MergeScreenPlanAudits(audit.ScreenPlans, planAudit)
		p.logScreenPlanAudit(ctx, audit.ScreenPlans)
		if err := p.persistLLMAudit(ctx, outputDir, bundle, mapping, audit); err != nil {
			return fmt.Errorf("persist alignment artifacts: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return fmt.Errorf("failed to create output directory: %w", err)
	}
	mergedPath := filepath.Join(outputDir, llmMergedFileName)
	if err := os.WriteFile(mergedPath, rendered, 0644); err != nil {
		return fmt.Errorf("write merged subtitles: %w", err)
	}

	if pctx.Metadata == nil {
		pctx.Metadata = make(map[string]interface{})
	}
	// The renderer already applied the final styles, PlayRes and explicit
	// positions; prevent the style processor from rewriting them.
	pctx.Metadata[subtitlellm.MetadataLLMStyled] = true
	pctx.MergedSubPath = mergedPath

	log.Info(ctx, "merge_completed", "Merge completed", zap.String("path", mergedPath))
	return nil
}

// mergeDirPath returns the isolated temp directory path under the video's folder.
func mergeDirPath(videoPath string) string {
	return filepath.Join(filepath.Dir(videoPath), fmt.Sprintf(".fusionn-merge-%s", uuid.New().String()))
}

// createMergeDir creates the isolated temp directory used by DuoSubs.
func createMergeDir(videoPath string) (string, error) {
	outputDir := mergeDirPath(videoPath)
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create output directory: %w", err)
	}
	return outputDir, nil
}

// convertChineseFile converts a Traditional Chinese subtitle on a private copy
// inside the merge directory and returns its path along with the validated
// source bundle. OpenCC substitutes text line by line, so native ASS
// alignment/position metadata is preserved; the source file is untouched. An
// empty path means conversion was disabled or failed and the caller should keep
// the original track.
func (p *MergerProcessor) convertChineseFile(ctx context.Context, enPath, zhPath, outputDir string) (string, *subtitlellm.Bundle, error) {
	log := logger.Component("merger")
	if !p.openccConfig.Enabled {
		log.Warn(ctx, "conversion_disabled", "Traditional Chinese conversion requested but OpenCC is disabled, using original Chinese text")
		return "", nil, nil
	}
	if p.convertOpenCC == nil {
		return "", nil, errors.New("opencc converter is not configured")
	}

	configName := p.openccConfig.Config
	if configName == "" {
		configName = "t2s.json"
	}
	outputPath := filepath.Join(outputDir, "zh.converted"+filepath.Ext(zhPath))
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return "", nil, fmt.Errorf("failed to create output directory: %w", err)
	}
	if err := p.convertOpenCC(ctx, zhPath, outputPath, configName); err != nil {
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		log.Warn(ctx, "conversion_failed", "OpenCC conversion failed, using original Chinese text", zap.Error(err))
		return "", nil, nil
	}
	// The converted file must still parse as a matching source track; otherwise
	// discard it rather than changing the mapping.
	bundle, err := subtitlellm.LoadSources(enPath, outputPath)
	if err != nil {
		log.Warn(ctx, "conversion_parse_failed", "Failed to parse converted Chinese subtitles, using original text", zap.Error(err))
		return "", nil, nil
	}
	log.Info(ctx, "conversion_applied", "Applied OpenCC Traditional to Simplified conversion",
		zap.String("path", outputPath))
	return outputPath, &bundle, nil
}

func (p *MergerProcessor) runAlignWords(ctx context.Context, videoPath string, cues []subtitlellm.Cue, cfg config.LLMConfig, probe *executor.FFProbeOutput) (subtitlellm.WordTimings, error) {
	if p.alignWords != nil {
		return p.alignWords(ctx, videoPath, cues, cfg, probe)
	}
	return subtitlellm.AlignWordCuesWithProbe(ctx, videoPath, cues, cfg, probe)
}

func (p *MergerProcessor) probeVideo(ctx context.Context, pctx *ProcessingContext) (*executor.FFProbeOutput, error) {
	if pctx.ProbeOutput != nil {
		return pctx.ProbeOutput, nil
	}
	if pctx.VideoPath == "" || p.probe == nil {
		return nil, nil
	}
	return p.probe(ctx, pctx.VideoPath)
}

// videoDimensions probes the video for renderer geometry. Failures fall back
// to unknown dimensions, which makes the renderer use the configured style
// unchanged. Cancellation is never treated as a fallback.
func (p *MergerProcessor) videoDimensions(ctx context.Context, videoPath string) (int, int) {
	pctx := &ProcessingContext{VideoPath: videoPath}
	probeOutput, err := p.probeVideo(ctx, pctx)
	return p.dimensionsFromProbe(ctx, pctx, probeOutput, err)
}

// dimensionsFromProbe extracts renderer geometry from an already-fetched probe.
// Failures fall back to unknown dimensions, which makes the renderer use the
// configured style unchanged. Cancellation is never treated as a fallback.
func (p *MergerProcessor) dimensionsFromProbe(ctx context.Context, pctx *ProcessingContext, probeOutput *executor.FFProbeOutput, probeErr error) (int, int) {
	if pctx.VideoPath == "" || (pctx.ProbeOutput == nil && p.probe == nil) {
		return 0, 0
	}
	if probeErr != nil {
		if ctx.Err() == nil {
			logger.Component("merger").Warn(ctx, "resolution_probe_failed",
				"Failed to detect video resolution, using configured ASS style", zap.Error(probeErr))
		}
		return 0, 0
	}
	if probeOutput != nil {
		if width, height, ok := videoDimensions(probeOutput); ok {
			return width, height
		}
	}
	logger.Component("merger").Warn(ctx, "resolution_probe_failed",
		"Failed to detect video resolution, using configured ASS style")
	return 0, 0
}

func (p *MergerProcessor) llmArtifactRoot(outputDir string, bundle subtitlellm.Bundle, mapping subtitlellm.Mapping) string {
	if strings.TrimSpace(p.llmConfig.CacheDir) != "" {
		return filepath.Join(p.llmConfig.CacheDir, llmArtifactDirName, artifactID(bundle, mapping))
	}
	return filepath.Join(outputDir, llmArtifactDirName, artifactID(bundle, mapping))
}

// persistLLMArtifacts writes sources, mapping and audit JSON without any
// credential fields. Artifacts are only persisted when the alignment cache is
// enabled; with the cache disabled the merger works request-only.
//
// The layout mirrors the prototype (<root>/sources.json +
// <root>/alignment/mapping.json) so a persisted mapping can be re-imported
// directly through subtitle.llm.mapping_path. A configured cache_dir is the
// persistent, merge-isolation-safe location; without one the diagnostics go to
// the isolated merge directory for this run.
func (p *MergerProcessor) persistLLMArtifacts(ctx context.Context, outputDir string, bundle subtitlellm.Bundle, mapping subtitlellm.Mapping, audit subtitlellm.Audit) error {
	if !p.llmConfig.CacheEnabled || mapping.Fingerprint == "" {
		return nil
	}
	log := logger.Component("merger")

	// A prune must not remove an artifact directory while this write runs.
	llmArtifactSetMu.RLock()
	defer llmArtifactSetMu.RUnlock()

	artifactRoot := p.llmArtifactRoot(outputDir, bundle, mapping)
	alignmentDir := filepath.Join(artifactRoot, "alignment")

	paths := []struct {
		name  string
		path  string
		value any
	}{
		{"sources", filepath.Join(artifactRoot, "sources.json"), bundle},
		{"mapping", filepath.Join(alignmentDir, "mapping.json"), mapping},
		{"audit", filepath.Join(alignmentDir, "audit.json"), audit},
	}
	for _, artifact := range paths {
		if err := writeJSONFile(artifact.path, artifact.value); err != nil {
			return fmt.Errorf("save LLM %s artifact %s: %w", artifact.name, artifact.path, err)
		}
	}
	log.Debug(ctx, "artifacts_saved", "Saved LLM alignment artifacts", zap.String("path", artifactRoot))
	return nil
}

// persistLLMAudit updates only alignment/audit.json after rendering completes,
// avoiding rewriting unchanged sources.json and mapping.json.
func (p *MergerProcessor) persistLLMAudit(ctx context.Context, outputDir string, bundle subtitlellm.Bundle, mapping subtitlellm.Mapping, audit subtitlellm.Audit) error {
	if !p.llmConfig.CacheEnabled || mapping.Fingerprint == "" {
		return nil
	}

	// A prune must not remove an artifact directory while this write runs.
	llmArtifactSetMu.RLock()
	defer llmArtifactSetMu.RUnlock()

	auditPath := filepath.Join(p.llmArtifactRoot(outputDir, bundle, mapping), "alignment", "audit.json")
	if err := writeJSONFile(auditPath, audit); err != nil {
		return fmt.Errorf("save LLM audit artifact %s: %w", auditPath, err)
	}
	return nil
}

// artifactID names one artifact directory. The suffix is deterministic from
// the mapping fingerprint so reruns replace diagnostics in place instead of
// accumulating directories; the bundle prefix keeps it recognizable.
func artifactID(bundle subtitlellm.Bundle, mapping subtitlellm.Mapping) string {
	suffix := mapping.Fingerprint
	if len(suffix) > 16 {
		suffix = suffix[:16]
	}
	prefix := bundle.Fingerprint
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	return prefix + "-" + suffix
}

// writeJSONFile atomically writes indented JSON.
func writeJSONFile(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if _, err := temp.Write(append(data, '\n')); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempName, path)
}

// logScreenPlanAudit reports the screen-plan outcome of one run.
func (p *MergerProcessor) logScreenPlanAudit(ctx context.Context, audit *subtitlellm.ScreenPlanAudit) {
	if audit == nil {
		return
	}
	rejected := 0
	for _, count := range audit.Rejected {
		rejected += count
	}
	logger.Component("merger").Info(ctx, "screen_plan_audit", "Screen plan audit",
		zap.Int("candidates", audit.Candidates), zap.Int("requested", audit.Requested),
		zap.Int("applied", audit.Applied), zap.Int("rejected", rejected),
		zap.Int("requests", audit.Requests), zap.Int("cache_hits", audit.CacheHits))
}

// logLLMAudit reports deterministic counts and provenance only. Rejected model
// rows are never logged, and no credentials exist in the audit.
func (p *MergerProcessor) logLLMAudit(ctx context.Context, audit subtitlellm.Audit) {
	log := logger.Component("merger")
	log.Info(ctx, "alignment_audit", "LLM alignment audit",
		zap.Int("rejected", len(audit.Rejected)), zap.Int("conflicts", len(audit.Conflicts)),
		zap.Int("restored_en", len(audit.Restored["en"])), zap.Int("restored_zh", len(audit.Restored["zh"])),
		zap.Int("context_duplicates", audit.ContextDuplicates),
		zap.Int("failed_windows", len(audit.FailedWindows)), zap.Int("cache_hits", audit.CacheHits))
	if len(audit.FailedWindows) > 0 {
		log.Warn(ctx, "alignment_degraded", "LLM alignment degraded, timing-based pairing used",
			zap.Int("failed_windows", len(audit.FailedWindows)))
		for _, f := range audit.WindowFailures {
			log.Debug(ctx, "window_failure", "LLM window failure",
				zap.Int("window", f.Window), logger.Preview(f.Reason))
		}
	}
	pairing := audit.Pairing
	log.Info(ctx, "pairing_summary", "LLM pairing summary",
		zap.Int("en_paired", pairing.ENPaired), zap.Int("en_total", pairing.ENTotal),
		zap.Float64("en_ratio", pairing.ENRatio()),
		zap.Int("zh_paired", pairing.ZHPaired), zap.Int("zh_total", pairing.ZHTotal),
		zap.Float64("zh_ratio", pairing.ZHRatio()),
		zap.Int("timing_paired_en", len(audit.TimingPaired["en"])),
		zap.Int("timing_paired_zh", len(audit.TimingPaired["zh"])))
	if pairing.Low() {
		log.Warn(ctx, "pairing_low", "Only part of the English dialogue has a Chinese partner, check that the Chinese subtitle matches this video",
			zap.Float64("en_ratio", pairing.ENRatio()))
	}
	if audit.Provenance != nil {
		log.Info(ctx, "mapping_provenance", "LLM mapping provenance",
			zap.String("source", audit.Provenance.Source),
			zap.String("mapping_model", audit.Provenance.MappingModel),
			zap.String("configured_model", audit.Provenance.ConfiguredModel),
			zap.Bool("model_mismatch", audit.Provenance.ModelMismatch))
		log.Debug(ctx, "mapping_provenance_detail", "LLM mapping provenance detail",
			logger.Preview(audit.Provenance.MappingPath))
	}
}
