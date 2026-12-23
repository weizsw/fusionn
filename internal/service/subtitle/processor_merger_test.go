package subtitle

import (
	"testing"

	"github.com/fusionn/internal/config"
)

func mergerTestSubtitleConfig() config.SubtitleConfig {
	return config.SubtitleConfig{}
}

func TestMergerProcessor_Name(t *testing.T) {
	p, err := NewConfiguredMergerProcessor(mergerTestSubtitleConfig())
	if err != nil {
		t.Fatalf("NewConfiguredMergerProcessor() error = %v", err)
	}
	if got := p.Name(); got != "merger" {
		t.Errorf("Name() = %v, want %v", got, "merger")
	}
}

func TestMergerProcessor_ShouldRun(t *testing.T) {
	tests := []struct {
		name string
		pctx *ProcessingContext
		want bool
	}{
		{
			name: "both subtitles present",
			pctx: &ProcessingContext{
				EnglishSubPath: "/path/to/english.srt",
				ChineseSubPath: "/path/to/chinese.srt",
			},
			want: true,
		},
		{
			name: "missing english subtitle",
			pctx: &ProcessingContext{
				EnglishSubPath: "",
				ChineseSubPath: "/path/to/chinese.srt",
			},
			want: false,
		},
		{
			name: "missing chinese subtitle",
			pctx: &ProcessingContext{
				EnglishSubPath: "/path/to/english.srt",
				ChineseSubPath: "",
			},
			want: false,
		},
		{
			name: "both subtitles missing",
			pctx: &ProcessingContext{
				EnglishSubPath: "",
				ChineseSubPath: "",
			},
			want: false,
		},
		{
			name: "skip when merged path already set",
			pctx: &ProcessingContext{
				EnglishSubPath: "/path/to/english.srt",
				ChineseSubPath: "/path/to/chinese.srt",
				MergedSubPath:  "/path/to/already_merged.ass",
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := NewConfiguredMergerProcessor(mergerTestSubtitleConfig())
			if err != nil {
				t.Fatalf("NewConfiguredMergerProcessor() error = %v", err)
			}
			if got := p.ShouldRun(tt.pctx); got != tt.want {
				t.Errorf("ShouldRun() = %v, want %v", got, tt.want)
			}
		})
	}
}
