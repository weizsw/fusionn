package subtitle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fusionn/internal/config"
	"github.com/fusionn/pkg/logger"
)

// openccConverter is the OpenCC seam shared by the LLM merger and the
// already-bilingual path so tests do not need the opencc binary.
type openccConverter func(ctx context.Context, inputPath, outputPath, configName string) error

// convertChineseSubtitle converts this Chinese subtitle text to Simplified
// Chinese using OpenCC. Temporary files are created inside workDir (the job's
// merge directory). It returns the converted text and whether a conversion was
// applied. OpenCC failures and a disabled config keep the original text and log
// a warning; cancellation and a missing converter are returned as errors.
func convertChineseSubtitle(ctx context.Context, text, workDir string, cfg config.OpenCCConfig, convert openccConverter) (string, bool, error) {
	log := logger.Component("conversion")
	if !cfg.Enabled {
		log.Warn(ctx, "conversion_disabled", "Traditional Chinese conversion requested but OpenCC is disabled, using original Chinese text")
		return text, false, nil
	}
	if convert == nil {
		return "", false, errors.New("opencc converter is not configured")
	}
	if err := os.MkdirAll(workDir, 0755); err != nil {
		return "", false, fmt.Errorf("failed to create output directory: %w", err)
	}

	configName := cfg.Config
	if configName == "" {
		configName = "t2s.json"
	}
	inputPath := filepath.Join(workDir, fmt.Sprintf("fusionn-opencc-input-%s.txt", uuid.New().String()))
	outputPath := filepath.Join(workDir, fmt.Sprintf("fusionn-opencc-output-%s.txt", uuid.New().String()))
	defer os.Remove(inputPath)
	defer os.Remove(outputPath)

	if err := os.WriteFile(inputPath, []byte(text), 0644); err != nil {
		return "", false, fmt.Errorf("write opencc input: %w", err)
	}
	if err := convert(ctx, inputPath, outputPath, configName); err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		log.Warn(ctx, "conversion_failed", "OpenCC conversion failed, using original Chinese text", zap.Error(err))
		return text, false, nil
	}
	converted, err := os.ReadFile(outputPath)
	if err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		log.Warn(ctx, "conversion_parse_failed", "Failed to read converted Chinese subtitles, using original text", zap.Error(err))
		return text, false, nil
	}
	log.Info(ctx, "conversion_applied", "Applied OpenCC Traditional to Simplified conversion",
		zap.String("path", outputPath))
	return string(converted), true, nil
}
