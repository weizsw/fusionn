package subtitlellm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/fusionn/internal/config"
	"github.com/fusionn/internal/executor"
	"github.com/fusionn/pkg/logger"
)

const (
	wordAlignBatchSize      = 4
	wordAlignExtractWorkers = 4
)

var (
	errWordAlignBatchNotFound = errors.New("word alignment batch endpoint not found")
	wordAlignTransport        = newWordAlignTransport()
)

func newWordAlignTransport() *http.Transport {
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr := base.Clone()
		tr.MaxIdleConnsPerHost = 8
		return tr
	}
	return &http.Transport{MaxIdleConnsPerHost: 8}
}

// SelectWordAlignAudioStream returns the preferred English audio stream from an
// ffprobe output, falling back to the first audio stream if none is tagged as
// English.
func SelectWordAlignAudioStream(probe *executor.FFProbeOutput) *executor.StreamInfo {
	if probe == nil {
		return nil
	}
	var audio *executor.StreamInfo
	for i := range probe.Streams {
		s := &probe.Streams[i]
		if s.CodecType != "audio" {
			continue
		}
		if audio == nil {
			audio = s
		}
		lang := strings.ToLower(s.Tags["language"])
		if lang == "eng" || lang == "en" || strings.HasPrefix(lang, "en-") {
			audio = s
			break
		}
	}
	return audio
}

// AlignWords uploads short English audio clips and their source transcripts.
// No video paths cross the HTTP boundary. Results use the video's clock.
// A failed request returns completed cues plus an error; callers can keep
// those times and render the remaining cues with proportional timing.
func AlignWords(ctx context.Context, videoPath string, bundle Bundle, cfg config.LLMConfig) (WordTimings, error) {
	return AlignWordsFor(ctx, videoPath, bundle, cfg, nil)
}

// AlignWordsFor also aligns the English cues that a screen plan cuts inside, so
// an in-cue cut uses word times when the audio is available.
func AlignWordsFor(ctx context.Context, videoPath string, bundle Bundle, cfg config.LLMConfig, plans []ScreenPlan) (WordTimings, error) {
	return AlignWordCuesWithProbe(ctx, videoPath, WordAlignmentCuesFor(bundle, cfg, plans), cfg, nil)
}

// AlignWordCuesWithProbe aligns the provided English cues, reusing probe when
// non-nil instead of running ffprobe again.
func AlignWordCuesWithProbe(ctx context.Context, videoPath string, cues []Cue, cfg config.LLMConfig, probe *executor.FFProbeOutput) (WordTimings, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.WordAlignURL == "" || videoPath == "" || len(cues) == 0 {
		return nil, nil
	}
	if probe == nil {
		var err error
		probe, err = executor.FFProbe(ctx, videoPath)
		if err != nil {
			return nil, fmt.Errorf("probe audio for word alignment: %w", err)
		}
	}
	audio := SelectWordAlignAudioStream(probe)
	if audio == nil {
		return nil, fmt.Errorf("video has no audio for word alignment")
	}
	extract := func(ctx context.Context, cue Cue) ([]byte, int, error) {
		start := max(0, cue.Start-300)
		duration := cue.End + 300 - start
		args := []string{
			"-nostdin", "-v", "error", "-ss", strconv.FormatFloat(float64(start)/1000, 'f', 3, 64),
			"-i", videoPath, "-t", strconv.FormatFloat(float64(duration)/1000, 'f', 3, 64),
			"-map", fmt.Sprintf("0:%d", audio.Index), "-vn", "-sn", "-dn",
		}
		if hasCenterChannel(audio.ChannelLayout) {
			args = append(args, "-af", "pan=mono|c0=FC")
		}
		args = append(args, "-ac", "1", "-ar", "16000", "-f", "wav", "pipe:1")
		cmd := exec.CommandContext(ctx, "ffmpeg", args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		data, err := cmd.Output()
		if err != nil {
			logger.Component("word_alignment").Debug(ctx, "extract_failed_detail", "Cue extraction failed",
				zap.Int("cue", cue.ID), logger.Preview(stderr.String()))
			return nil, 0, fmt.Errorf("extract English cue %d: %w", cue.ID, err)
		}
		return data, start, nil
	}
	return alignWordCuesWithCache(ctx, videoPath, cues, cfg, audio, extract, wordAlignBatchSize)
}

type wordAlignCacheRecord struct {
	RequestHash string       `json:"request_hash"`
	Words       []WordTiming `json:"words"`
}

type wordAlignCacheTarget struct {
	path string
	hash string
}

func wordAlignCueHash(baseURL string, fileSize, modTimeNano int64, audioIndex int, audioLayout string, cue Cue) string {
	payload, _ := json.Marshal([]any{
		"wordalign-v1",
		strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		fileSize,
		modTimeNano,
		audioIndex,
		audioLayout,
		cue.Start,
		cue.End,
		cue.Display,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func validCachedWordTimings(words []WordTiming, cue Cue) bool {
	if len(words) == 0 {
		return false
	}
	maxEndMS := max(0, cue.Start-300) + 31000
	for _, w := range words {
		if w.StartMS < 0 || w.EndMS < w.StartMS || w.EndMS > maxEndMS {
			return false
		}
	}
	return true
}

func readWordAlignCacheRecord(path, requestHash string, cue Cue) ([]WordTiming, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var record wordAlignCacheRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, false
	}
	if record.RequestHash != requestHash || !validCachedWordTimings(record.Words, cue) {
		return nil, false
	}
	return record.Words, true
}

func writeWordAlignCacheRecord(path, requestHash string, words []WordTiming) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(wordAlignCacheRecord{
		RequestHash: requestHash,
		Words:       words,
	})
	if err != nil {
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

func alignWordCuesWithCache(
	ctx context.Context,
	videoPath string,
	cues []Cue,
	cfg config.LLMConfig,
	audio *executor.StreamInfo,
	extract func(context.Context, Cue) ([]byte, int, error),
	batchSize int,
) (WordTimings, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(cues) == 0 {
		return WordTimings{}, nil
	}

	result := WordTimings{}
	var uncached []Cue
	var targets map[int]wordAlignCacheTarget

	cacheDir := ""
	if cfg.CacheEnabled && strings.TrimSpace(cfg.CacheDir) != "" {
		if info, err := os.Stat(videoPath); err == nil {
			cacheDir = filepath.Join(cfg.CacheDir, cacheNamespace)
			targets = make(map[int]wordAlignCacheTarget, len(cues))
			for _, cue := range cues {
				digest := wordAlignCueHash(cfg.WordAlignURL, info.Size(), info.ModTime().UnixNano(), audio.Index, audio.ChannelLayout, cue)
				path := filepath.Join(cacheDir, "word-"+digest[:16]+".json")
				if words, ok := readWordAlignCacheRecord(path, digest, cue); ok {
					touchCacheRecord(ctx, path)
					result[cue.ID] = words
					continue
				}
				targets[cue.ID] = wordAlignCacheTarget{path: path, hash: digest}
				uncached = append(uncached, cue)
			}
		}
	}
	if cacheDir == "" {
		uncached = cues
	}
	if len(uncached) == 0 {
		return result, nil
	}

	var onAligned func(Cue, []WordTiming)
	if len(targets) > 0 {
		onAligned = func(cue Cue, words []WordTiming) {
			target, ok := targets[cue.ID]
			if !ok {
				return
			}
			if err := writeWordAlignCacheRecord(target.path, target.hash, words); err != nil {
				logger.Component("word_alignment").Debug(ctx, "cache_write_failed", "Failed to write word alignment cache",
					zap.Int("cue", cue.ID), zap.Error(err))
			}
		}
	}

	aligned, err := collectWordTimingsBatchedWithHook(ctx, uncached, cfg, extract, batchSize, onAligned)
	for id, words := range aligned {
		result[id] = words
	}
	return result, err
}

func hasCenterChannel(layout string) bool {
	if strings.Contains(layout, "FC") {
		return true
	}
	switch layout {
	case "3.0", "3.1", "4.0", "4.1", "5.0", "5.0(side)", "5.1", "5.1(side)",
		"6.0", "6.1", "6.1(back)", "7.0", "7.0(front)", "7.1", "7.1(wide)", "7.1(wide-side)",
		"hexagonal", "octagonal", "hexadecagonal":
		return true
	}
	return false
}

type extractedClip struct {
	cue    Cue
	wav    []byte
	offset int
	err    error
}

func collectWordTimings(ctx context.Context, bundle Bundle, cfg config.LLMConfig, plans []ScreenPlan, extract func(context.Context, Cue) ([]byte, int, error)) (WordTimings, error) {
	return collectWordTimingsBatched(ctx, WordAlignmentCuesFor(bundle, cfg, plans), cfg, extract, 1)
}

func collectWordTimingsBatched(ctx context.Context, cues []Cue, cfg config.LLMConfig, extract func(context.Context, Cue) ([]byte, int, error), batchSize int) (WordTimings, error) {
	return collectWordTimingsBatchedWithHook(ctx, cues, cfg, extract, batchSize, nil)
}

func collectWordTimingsBatchedWithHook(
	ctx context.Context,
	cues []Cue,
	cfg config.LLMConfig,
	extract func(context.Context, Cue) ([]byte, int, error),
	batchSize int,
	onAligned func(Cue, []WordTiming),
) (WordTimings, error) {
	result := WordTimings{}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if len(cues) == 0 {
		return result, nil
	}
	if batchSize <= 0 {
		batchSize = 1
	}

	client := &http.Client{Transport: wordAlignTransport}
	workers := min(wordAlignExtractWorkers, len(cues))
	prefetchLimit := max(batchSize, workers)

	extractCtx, cancelExtract := context.WithCancel(ctx)
	slots := make([]chan extractedClip, len(cues))
	for i := range slots {
		slots[i] = make(chan extractedClip, 1)
	}
	prefetchSem := make(chan struct{}, prefetchLimit)
	jobs := make(chan int)

	var wg sync.WaitGroup
	defer func() {
		cancelExtract()
		wg.Wait()
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(jobs)
		for i := range cues {
			if extractCtx.Err() != nil {
				return
			}
			select {
			case prefetchSem <- struct{}{}:
			case <-extractCtx.Done():
				return
			}
			select {
			case jobs <- i:
			case <-extractCtx.Done():
				return
			}
		}
	}()

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if extractCtx.Err() != nil {
					return
				}
				clipCtx, cancel := context.WithTimeout(extractCtx, 60*time.Second)
				wav, offset, err := extract(clipCtx, cues[i])
				cancel()
				slots[i] <- extractedClip{
					cue:    cues[i],
					wav:    wav,
					offset: offset,
					err:    err,
				}
			}
		}()
	}

	singleFallback := batchSize <= 1
	alignBatch := func(batch []extractedClip) error {
		if len(batch) == 0 {
			return nil
		}
		if !singleFallback && len(batch) > 1 {
			batchCtx, cancel := context.WithTimeout(ctx, time.Duration(len(batch))*60*time.Second)
			batchWords, err := requestWordTimingsBatch(batchCtx, client, cfg.WordAlignURL, batch)
			cancel()
			if err == nil {
				for j, words := range batchWords {
					if len(words) > 0 {
						result[batch[j].cue.ID] = words
						if onAligned != nil {
							onAligned(batch[j].cue, words)
						}
					}
				}
				return nil
			}
			if !errors.Is(err, errWordAlignBatchNotFound) {
				return fmt.Errorf("align English cue %d: %w", batch[0].cue.ID, err)
			}
			singleFallback = true
		}
		for _, clip := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			clipCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			words, err := requestWordTimings(clipCtx, client, cfg.WordAlignURL, clip.cue.Display, clip.wav, clip.offset)
			cancel()
			if err != nil {
				return fmt.Errorf("align English cue %d: %w", clip.cue.ID, err)
			}
			if len(words) > 0 {
				result[clip.cue.ID] = words
				if onAligned != nil {
					onAligned(clip.cue, words)
				}
			}
		}
		return nil
	}

	batch := make([]extractedClip, 0, batchSize)
	for i := 0; i < len(cues); i++ {
		var clip extractedClip
		select {
		case clip = <-slots[i]:
		case <-ctx.Done():
			return result, ctx.Err()
		}
		select {
		case <-prefetchSem:
		default:
		}
		if clip.err != nil {
			if len(batch) > 0 && ctx.Err() == nil {
				_ = alignBatch(batch)
			}
			return result, fmt.Errorf("align English cue %d: %w", clip.cue.ID, clip.err)
		}
		batch = append(batch, clip)
		limit := batchSize
		if singleFallback {
			limit = 1
		}
		if len(batch) >= limit || i == len(cues)-1 {
			if err := alignBatch(batch); err != nil {
				return result, err
			}
			batch = batch[:0]
		}
	}
	return result, nil
}

type rawWordTiming struct {
	Text  string  `json:"text"`
	Start float64 `json:"start_time"`
	End   float64 `json:"end_time"`
}

func parseWordTimings(raw []rawWordTiming, offset int) ([]WordTiming, error) {
	words := make([]WordTiming, len(raw))
	for i, word := range raw {
		if math.IsNaN(word.Start) || math.IsInf(word.Start, 0) || math.IsNaN(word.End) || math.IsInf(word.End, 0) || word.Start < 0 || word.End < word.Start || word.End > 31 {
			return nil, fmt.Errorf("invalid word time at index %d", i)
		}
		words[i] = WordTiming{
			Text:    word.Text,
			StartMS: offset + int(math.Round(word.Start*1000)),
			EndMS:   offset + int(math.Round(word.End*1000)),
		}
	}
	return words, nil
}

func requestWordTimings(ctx context.Context, client *http.Client, baseURL, text string, wav []byte, offset int) ([]WordTiming, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "clip.wav")
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(wav); err != nil {
		return nil, err
	}
	for key, value := range map[string]string{"text": text, "language": "English"} {
		if err := writer.WriteField(key, value); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/align", &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	// word-align logs each request under this ID, so its lines can be found
	// from the job that sent them; without one it generates its own.
	if requestID := logger.RequestID(ctx); requestID != "" {
		req.Header.Set("X-Request-ID", requestID)
	}
	response, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		_ = response.Body.Close()
	}()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("word alignment HTTP status %d", response.StatusCode)
	}
	var payload struct {
		Words []rawWordTiming `json:"words"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode word alignment: %w", err)
	}
	return parseWordTimings(payload.Words, offset)
}

type batchAlignManifestItem struct {
	Text     string `json:"text"`
	Language string `json:"language"`
}

type batchAlignManifest struct {
	Items []batchAlignManifestItem `json:"items"`
}

func requestWordTimingsBatch(ctx context.Context, client *http.Client, baseURL string, clips []extractedClip) ([][]WordTiming, error) {
	manifest := batchAlignManifest{
		Items: make([]batchAlignManifestItem, len(clips)),
	}
	for i, clip := range clips {
		manifest.Items[i] = batchAlignManifestItem{
			Text:     clip.cue.Display,
			Language: "English",
		}
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("manifest", string(manifestBytes)); err != nil {
		return nil, err
	}
	for i, clip := range clips {
		part, err := writer.CreateFormFile(fmt.Sprintf("file_%d", i), fmt.Sprintf("clip_%d.wav", i))
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(clip.wav); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/align/batch", &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if requestID := logger.RequestID(ctx); requestID != "" {
		req.Header.Set("X-Request-ID", requestID)
	}

	response, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		_ = response.Body.Close()
	}()
	if response.StatusCode == http.StatusNotFound {
		return nil, errWordAlignBatchNotFound
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("word alignment HTTP status %d", response.StatusCode)
	}

	var payload struct {
		Results []struct {
			Words []rawWordTiming `json:"words"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode word alignment batch: %w", err)
	}
	if len(payload.Results) != len(clips) {
		return nil, fmt.Errorf("word alignment batch returned %d results for %d clips", len(payload.Results), len(clips))
	}

	out := make([][]WordTiming, len(clips))
	for i, item := range payload.Results {
		words, err := parseWordTimings(item.Words, clips[i].offset)
		if err != nil {
			return nil, fmt.Errorf("batch item %d: %w", i, err)
		}
		out[i] = words
	}
	return out, nil
}
