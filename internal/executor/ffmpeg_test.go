package executor

import (
	"context"
	"reflect"
	"testing"
)

func TestBuildExtractSubtitlesArgs(t *testing.T) {
	t.Run("single srt track", func(t *testing.T) {
		got := buildExtractSubtitlesArgs("/media/Episode.mkv", []SubtitleExtraction{
			{StreamIndex: 2, OutputPath: "/media/Episode.eng.srt", Codec: "srt"},
		})
		want := []string{
			"-v", "quiet",
			"-i", "/media/Episode.mkv",
			"-map", "0:2",
			"-c:s", "srt",
			"-y", "/media/Episode.eng.srt",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("args = %v, want %v", got, want)
		}
	})

	t.Run("multiple tracks with mixed codecs", func(t *testing.T) {
		got := buildExtractSubtitlesArgs("/media/Episode.mkv", []SubtitleExtraction{
			{StreamIndex: 2, OutputPath: "/media/eng.ass", Codec: "copy"},
			{StreamIndex: 4, OutputPath: "/media/chs.srt", Codec: "srt"},
		})
		want := []string{
			"-v", "quiet",
			"-i", "/media/Episode.mkv",
			"-map", "0:2",
			"-c:s", "copy",
			"-y", "/media/eng.ass",
			"-map", "0:4",
			"-c:s", "srt",
			"-y", "/media/chs.srt",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("args = %v, want %v", got, want)
		}
	})
}

func TestExtractSubtitlesEmptyTracksIsNoop(t *testing.T) {
	if err := ExtractSubtitles(context.Background(), "/nonexistent/video.mkv", nil); err != nil {
		t.Fatalf("ExtractSubtitles(nil) = %v, want nil", err)
	}
}
