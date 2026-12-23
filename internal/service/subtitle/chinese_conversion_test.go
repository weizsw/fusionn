package subtitle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fusionn/internal/config"
)

func TestConvertChineseSubtitleUsesJobMergeDirAndInjectedConverter(t *testing.T) {
	workDir := filepath.Join(t.TempDir(), ".fusionn-merge-test")
	var sawDir string
	convert := func(_ context.Context, inputPath, outputPath, configName string) error {
		if configName != "t2s.json" {
			t.Fatalf("configName = %q, want t2s.json", configName)
		}
		if filepath.Dir(inputPath) != workDir || filepath.Dir(outputPath) != workDir {
			t.Fatalf("temp files not in job merge dir %q: input=%q output=%q", workDir, inputPath, outputPath)
		}
		sawDir = filepath.Dir(inputPath)
		data, err := os.ReadFile(inputPath)
		if err != nil {
			return err
		}
		if string(data) != "三天後" {
			t.Fatalf("converter saw %q", data)
		}
		return os.WriteFile(outputPath, []byte(strings.ReplaceAll(string(data), "後", "后")), 0644)
	}
	got, applied, err := convertChineseSubtitle(context.Background(), "三天後", workDir, config.OpenCCConfig{Enabled: true}, convert)
	if err != nil {
		t.Fatalf("convertChineseSubtitle error = %v", err)
	}
	if !applied || got != "三天后" {
		t.Fatalf("got %q applied=%v, want 三天后 true", got, applied)
	}
	if sawDir != workDir {
		t.Fatalf("converter dir = %q, want %q", sawDir, workDir)
	}
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("temp files left in merge dir: %v", entries)
	}
}

func TestConvertChineseSubtitleFailurePolicies(t *testing.T) {
	dir := t.TempDir()
	got, applied, err := convertChineseSubtitle(context.Background(), "三天後", dir, config.OpenCCConfig{Enabled: false}, nil)
	if err != nil || applied || got != "三天後" {
		t.Fatalf("disabled conversion = (%q, %v, %v), want original text", got, applied, err)
	}
	got, applied, err = convertChineseSubtitle(context.Background(), "三天後", dir, config.OpenCCConfig{Enabled: true}, func(context.Context, string, string, string) error {
		return errors.New("opencc failed")
	})
	if err != nil || applied || got != "三天後" {
		t.Fatalf("failed conversion = (%q, %v, %v), want original text and soft failure", got, applied, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = convertChineseSubtitle(ctx, "三天後", dir, config.OpenCCConfig{Enabled: true}, func(context.Context, string, string, string) error {
		return context.Canceled
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled conversion error = %v, want context.Canceled", err)
	}
}
