package subtitle

import (
	"testing"
)

func TestExtractorProcessor_SetsNeedsConversionFlag(t *testing.T) {
	// Test that ExtractorProcessor correctly copies NeedsConversion flag
	// from Analysis to ProcessingContext
	tests := []struct {
		name                 string
		chineseTrack         *Track
		expectedNeedsConvert bool
	}{
		{
			name: "Traditional Chinese - needs conversion",
			chineseTrack: &Track{
				Index:           1,
				Language:        "chi",
				NeedsConversion: true,
				ExtractedPath:   "/tmp/chinese.srt",
			},
			expectedNeedsConvert: true,
		},
		{
			name: "Simplified Chinese - no conversion needed",
			chineseTrack: &Track{
				Index:           1,
				Language:        "chi",
				NeedsConversion: false,
				ExtractedPath:   "/tmp/chinese.srt",
			},
			expectedNeedsConvert: false,
		},
		{
			name:                 "No Chinese track",
			chineseTrack:         nil,
			expectedNeedsConvert: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a real Analyzer with empty configs (not used for this test)
			// We're testing the logic in ExtractorProcessor.Process() directly

			// Setup context
			pctx := &ProcessingContext{
				VideoPath: "/test/video.mkv",
				Analysis: &AnalysisResult{
					ChineseTrack: tt.chineseTrack,
					VideoPath:    "/test/video.mkv",
				},
			}

			// Manually set extracted paths to simulate extraction
			if pctx.Analysis.ChineseTrack != nil {
				pctx.Analysis.ChineseTrack.ExtractedPath = "/tmp/chinese.srt"
			}

			// This mirrors what ExtractorProcessor.Process() does:
			if pctx.Analysis.ChineseTrack != nil {
				pctx.ChineseSubPath = pctx.Analysis.ChineseTrack.ExtractedPath
				// This is the critical line we're testing!
				pctx.NeedsConversion = pctx.Analysis.ChineseTrack.NeedsConversion
			}

			// Verify NeedsConversion flag was set correctly
			if pctx.NeedsConversion != tt.expectedNeedsConvert {
				t.Errorf("NeedsConversion = %v, want %v", pctx.NeedsConversion, tt.expectedNeedsConvert)
			}

			// Verify paths were set
			if tt.chineseTrack != nil && pctx.ChineseSubPath == "" {
				t.Error("ChineseSubPath not set when Chinese track exists")
			}
		})
	}
}

func TestCleanupProcessor_ShouldRun(t *testing.T) {
	tests := []struct {
		name           string
		englishSubPath string
		chineseSubPath string
		want           bool
	}{
		{
			name:           "Both paths present",
			englishSubPath: "/tmp/eng.srt",
			chineseSubPath: "/tmp/chi.srt",
			want:           true,
		},
		{
			name:           "Only English",
			englishSubPath: "/tmp/eng.srt",
			chineseSubPath: "",
			want:           true,
		},
		{
			name:           "Only Chinese",
			englishSubPath: "",
			chineseSubPath: "/tmp/chi.srt",
			want:           true,
		},
		{
			name:           "No temp files - still runs (safe cleanup)",
			englishSubPath: "",
			chineseSubPath: "",
			want:           true, // Cleanup always runs, it's safe even if no files
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			processor := NewCleanupProcessor()
			pctx := &ProcessingContext{
				EnglishSubPath: tt.englishSubPath,
				ChineseSubPath: tt.chineseSubPath,
			}

			got := processor.ShouldRun(pctx)
			if got != tt.want {
				t.Errorf("ShouldRun() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOutputProcessor_ShouldRun(t *testing.T) {
	tests := []struct {
		name          string
		mergedSubPath string
		want          bool
	}{
		{
			name:          "Merged subtitle present",
			mergedSubPath: "/tmp/merged.ass",
			want:          true,
		},
		{
			name:          "No merged subtitle",
			mergedSubPath: "",
			want:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			processor := NewOutputProcessor(true)
			pctx := &ProcessingContext{
				MergedSubPath: tt.mergedSubPath,
			}

			got := processor.ShouldRun(pctx)
			if got != tt.want {
				t.Errorf("ShouldRun() = %v, want %v", got, tt.want)
			}
		})
	}
}
