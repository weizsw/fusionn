package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"time"
)

// FFProbeOutput represents the structure of ffprobe JSON output.
type FFProbeOutput struct {
	Streams []StreamInfo `json:"streams"`
}

// StreamInfo represents a single stream from ffprobe.
type StreamInfo struct {
	Index         int               `json:"index"`
	CodecType     string            `json:"codec_type"`
	CodecName     string            `json:"codec_name"`
	Width         int               `json:"width"`
	Height        int               `json:"height"`
	ChannelLayout string            `json:"channel_layout"`
	Tags          map[string]string `json:"tags"`
	Disposition   map[string]int    `json:"disposition"`
}

// FFProbe executes ffprobe to list all streams in a video file.
func FFProbe(ctx context.Context, videoPath string) (*FFProbeOutput, error) {
	cmd := exec.CommandContext(ctx,
		"ffprobe",
		"-v", "quiet",
		"-print_format", "json",
		"-show_streams",
		videoPath,
	)

	var stdout bytes.Buffer // ffprobe result, parsed below
	tail := &boundedTail{}
	cmd.Stdout = &stdout
	cmd.Stderr = tail

	start := toolStarted(ctx, "ffprobe", cmd)
	err := cmd.Run()
	toolFinished(ctx, "ffprobe", start, err, tail.Diagnostic())
	if err != nil {
		return nil, fmt.Errorf("ffprobe failed: %w", err)
	}

	var output FFProbeOutput
	if err := json.Unmarshal(stdout.Bytes(), &output); err != nil {
		return nil, fmt.Errorf("failed to parse ffprobe output: %w", err)
	}

	return &output, nil
}

// SubtitleExtraction describes one subtitle stream to extract from a video file.
type SubtitleExtraction struct {
	StreamIndex int
	OutputPath  string
	Codec       string
}

// ExtractSubtitle extracts a subtitle track to an SRT file.
func ExtractSubtitle(ctx context.Context, videoPath string, streamIndex int, outputPath string) error {
	return ExtractSubtitles(ctx, videoPath, []SubtitleExtraction{
		{StreamIndex: streamIndex, OutputPath: outputPath, Codec: "srt"},
	})
}

// ExtractSubtitleNative copies a text subtitle stream without transcoding, so
// native ASS/SSA alignment tags, explicit positions and style tables survive.
func ExtractSubtitleNative(ctx context.Context, videoPath string, streamIndex int, outputPath string) error {
	return ExtractSubtitles(ctx, videoPath, []SubtitleExtraction{
		{StreamIndex: streamIndex, OutputPath: outputPath, Codec: "copy"},
	})
}

func buildExtractSubtitlesArgs(videoPath string, tracks []SubtitleExtraction) []string {
	args := make([]string, 0, 4+len(tracks)*6)
	args = append(args, "-v", "quiet", "-i", videoPath)
	for _, track := range tracks {
		args = append(args,
			"-map", fmt.Sprintf("0:%d", track.StreamIndex),
			"-c:s", track.Codec,
			"-y", // Overwrite output file
			track.OutputPath,
		)
	}
	return args
}

// ExtractSubtitles extracts one or more subtitle tracks in a single ffmpeg pass.
func ExtractSubtitles(ctx context.Context, videoPath string, tracks []SubtitleExtraction) error {
	if len(tracks) == 0 {
		return nil
	}

	cmd := exec.CommandContext(ctx, "ffmpeg", buildExtractSubtitlesArgs(videoPath, tracks)...)

	tail := &boundedTail{}
	cmd.Stderr = tail

	start := toolStarted(ctx, "ffmpeg", cmd)
	err := cmd.Run()
	toolFinished(ctx, "ffmpeg", start, err, tail.Diagnostic())
	if err != nil {
		return fmt.Errorf("ffmpeg extract failed: %w", err)
	}

	return nil
}

// CheckFFmpegAvailable checks if ffmpeg and ffprobe are installed.
func CheckFFmpegAvailable() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Check ffprobe
	if err := exec.CommandContext(ctx, "ffprobe", "-version").Run(); err != nil {
		return fmt.Errorf("ffprobe not found: %w", err)
	}

	// Check ffmpeg
	if err := exec.CommandContext(ctx, "ffmpeg", "-version").Run(); err != nil {
		return fmt.Errorf("ffmpeg not found: %w", err)
	}

	return nil
}
