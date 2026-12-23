package subtitlellm

import (
	"context"
	"errors"
	"fmt"

	"go.uber.org/zap"

	"github.com/fusionn/internal/config"
	"github.com/fusionn/internal/executor"
	"github.com/fusionn/pkg/logger"
)

// EpisodeRequest is the input to PlanEpisode: one source bundle (or its two
// source paths), the LLM and layout configuration, video geometry, and the LLM
// and word-timing ports.
type EpisodeRequest struct {
	// Bundle is the immutable pair of source tracks. When its Fingerprint is
	// empty, EnglishPath and ChinesePath are loaded with LoadSources.
	Bundle        Bundle
	EnglishPath   string
	ChinesePath   string
	Config        config.LLMConfig
	Style         config.ASSStyleConfig
	Width, Height int
	VideoPath     string
	// Translated pairs each English source with its Chinese translation without
	// asking the model.
	Translated bool
	// SourceSDH reports that the English source track is an SDH track.
	SourceSDH bool
	// StripSDHCues hides one-sided bracket-wrapped English sound cues on SDH
	// tracks at render time. Nil follows config (default true).
	StripSDHCues *bool
	// Engine sends the structured LLM questions. Nil uses NewEngine().
	Engine *Engine
	// WordTiming aligns English cues to word timestamps. Nil disables word
	// alignment, even when Config.WordAlignURL is set.
	WordTiming WordTimingPort
	// Probe returns the job's ffprobe output when word alignment or renderer
	// geometry needs it. Nil means no probe is available; the caller then owns
	// geometry through Dimensions or Width/Height.
	Probe func(ctx context.Context) (*executor.FFProbeOutput, error)
	// Dimensions turns the probe output into renderer geometry. Nil uses
	// Width and Height unchanged.
	Dimensions func(ctx context.Context, probe *executor.FFProbeOutput, probeErr error) (int, int)
	Hooks      EpisodeHooks
}

// EpisodeHooks let the caller persist diagnostics at the two points where the
// audit changes, without subtitlellm knowing where artifacts live.
type EpisodeHooks struct {
	// OnAligned runs after alignment and before rendering, even when alignment
	// failed, so alignment diagnostics survive a later render failure.
	OnAligned func(ctx context.Context, bundle Bundle, mapping Mapping, audit Audit) error
	// OnAudit runs after rendering has merged its screen-plan audit into the
	// alignment audit.
	OnAudit func(ctx context.Context, bundle Bundle, mapping Mapping, audit Audit) error
}

// WordTimingPort aligns selected English cues to word timestamps. The service
// implements it with its probe output and AlignWordCuesWithProbe, so
// subtitlellm itself never probes or runs ffmpeg.
type WordTimingPort interface {
	AlignWordCues(ctx context.Context, videoPath string, cues []Cue, cfg config.LLMConfig, probe *executor.FFProbeOutput) (WordTimings, error)
}

// PlanEpisode runs the complete subtitlellm merge pipeline for one episode. It
// starts base word alignment concurrently with alignment, computes the
// post-Align screen-plan delta cues, runs semantic recheck, split checks and
// screen plans, renders the bilingual ASS, and returns it with the complete
// audit, including the renderer's screen-plan audit merged in.
//
// The base word alignment runs concurrently with Align/AlignTranslated and is
// cancelled if alignment fails. Hooks observe the audit before rendering
// (OnAligned, even on alignment failure) and after rendering merges its plan
// audit (OnAudit, only when the renderer returned one). Subtitle text never
// comes from model output.
func PlanEpisode(ctx context.Context, req EpisodeRequest) ([]byte, Audit, error) {
	if err := ctx.Err(); err != nil {
		return nil, Audit{}, err
	}
	engine := req.Engine
	if engine == nil {
		engine = NewEngine()
	}
	cfg := req.Config
	bundle := req.Bundle
	if bundle.Fingerprint == "" && req.EnglishPath != "" && req.ChinesePath != "" {
		loaded, err := LoadSources(req.EnglishPath, req.ChinesePath)
		if err != nil {
			return nil, Audit{}, fmt.Errorf("load subtitle sources: %w", err)
		}
		bundle = loaded
	}

	type wordAlignResult struct {
		words WordTimings
		err   error
	}
	var (
		wordDone   chan wordAlignResult
		cancelWord context.CancelFunc
		wordWaited bool
		baseCueIDs map[int]struct{}
		probeOut   *executor.FFProbeOutput
		probeErr   error
		probed     bool
	)
	defer func() {
		if wordDone != nil && !wordWaited {
			<-wordDone
		}
	}()
	probeOnce := func() {
		if probed || req.Probe == nil {
			return
		}
		probed = true
		probeOut, probeErr = req.Probe(ctx)
	}

	if !req.Translated && cfg.WordAlignURL != "" && req.VideoPath != "" && req.WordTiming != nil {
		baseCues := wordAlignmentCues(bundle, cfg)
		if len(baseCues) > 0 {
			probeOnce()
			if err := ctx.Err(); err != nil {
				return nil, Audit{}, err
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
					w, e := req.WordTiming.AlignWordCues(wordCtx, req.VideoPath, baseCues, cfg, probeOut)
					wordDone <- wordAlignResult{words: w, err: e}
				}()
			}
		}
	}

	var (
		mapping  Mapping
		audit    Audit
		alignErr error
	)
	if req.Translated {
		mapping, audit, alignErr = alignTranslated(bundle)
		if alignErr != nil {
			return nil, audit, fmt.Errorf("translated subtitle mapping failed: %w", alignErr)
		}
	} else {
		mapping, audit, alignErr = engine.Align(ctx, bundle, cfg)
		if alignErr != nil && cancelWord != nil {
			cancelWord()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, audit, err
	}
	if req.Hooks.OnAligned != nil {
		if err := req.Hooks.OnAligned(ctx, bundle, mapping, audit); err != nil {
			return nil, audit, fmt.Errorf("persist alignment artifacts: %w", err)
		}
	}
	if alignErr != nil {
		if errors.Is(alignErr, context.Canceled) || errors.Is(alignErr, context.DeadlineExceeded) {
			return nil, audit, alignErr
		}
		return nil, audit, fmt.Errorf("llm alignment failed: %w", alignErr)
	}
	if len(audit.FailedWindows) > 0 {
		logger.Component("merger").Warn(ctx, "alignment_degraded", "LLM alignment partially failed, fell back to timing-based pairing",
			zap.Int("failed_windows", len(audit.FailedWindows)))
	}
	// Context cancellation can race a fully cached alignment; never render
	// after the caller has cancelled the job.
	if err := ctx.Err(); err != nil {
		return nil, audit, err
	}
	if !probed {
		probeOnce()
		if err := ctx.Err(); err != nil {
			return nil, audit, err
		}
	}
	width, height := req.Width, req.Height
	if req.Dimensions != nil {
		width, height = req.Dimensions(ctx, probeOut, probeErr)
	}

	var (
		words   WordTimings
		wordErr error
	)
	if wordDone != nil {
		baseRes := <-wordDone
		wordWaited = true
		cancelWord()
		if err := ctx.Err(); err != nil {
			return nil, audit, err
		}
		words, wordErr = baseRes.words, baseRes.err
		if wordErr == nil {
			allCues := wordAlignmentCuesFor(bundle, cfg, mapping.ScreenPlans)
			var deltaCues []Cue
			for _, cue := range allCues {
				if _, seen := baseCueIDs[cue.ID]; !seen {
					deltaCues = append(deltaCues, cue)
				}
			}
			if len(deltaCues) > 0 {
				deltaWords, deltaErr := req.WordTiming.AlignWordCues(ctx, req.VideoPath, deltaCues, cfg, probeOut)
				if err := ctx.Err(); err != nil {
					return nil, audit, err
				}
				if len(deltaWords) > 0 {
					if words == nil {
						words = make(WordTimings, len(deltaWords))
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
	} else if cfg.WordAlignURL != "" && req.VideoPath != "" {
		allCues := wordAlignmentCuesFor(bundle, cfg, mapping.ScreenPlans)
		if len(allCues) > 0 && req.WordTiming != nil {
			if probeErr != nil {
				wordErr = fmt.Errorf("probe audio for word alignment: %w", probeErr)
			} else {
				words, wordErr = req.WordTiming.AlignWordCues(ctx, req.VideoPath, allCues, cfg, probeOut)
				if err := ctx.Err(); err != nil {
					return nil, audit, err
				}
			}
		}
	}
	if wordErr != nil {
		logger.Component("merger").Warn(ctx, "word_alignment_stopped", "Word alignment stopped, remaining cues use proportional timing", zap.Error(wordErr))
	}
	if len(words) > 0 {
		logger.Component("merger").Debug(ctx, "word_timestamps_received", "Received word timestamps for long English cues", zap.Int("cues", len(words)))
	}

	stripSDHCues := req.StripSDHCues == nil || *req.StripSDHCues
	rendered, _, planAudit, hiddenAudit, err := renderPlanWithAudits(bundle, mapping, cfg, req.Style, width, height, words, req.SourceSDH && stripSDHCues)
	if err != nil {
		return nil, audit, fmt.Errorf("render bilingual subtitles: %w", err)
	}
	if hiddenAudit != nil {
		audit.HiddenSDHCues = hiddenAudit
	}
	if planAudit != nil || hiddenAudit != nil {
		audit.ScreenPlans = mergeScreenPlanAudits(audit.ScreenPlans, planAudit)
		if req.Hooks.OnAudit != nil {
			if err := req.Hooks.OnAudit(ctx, bundle, mapping, audit); err != nil {
				return nil, audit, fmt.Errorf("persist alignment artifacts: %w", err)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, audit, err
	}
	return rendered, audit, nil
}
