package subtitlellm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"github.com/fusionn/internal/config"
	"github.com/fusionn/pkg/logger"
)

// llmCallErrorKind classifies a failed model call.
type llmCallErrorKind int

const (
	llmCallDegradable llmCallErrorKind = iota + 1 // HTTP 4xx/5xx, malformed answer, retries exhausted
	llmCallContext                                // context canceled or deadline exceeded
	llmCallCacheIO                                // cache read or remove failure
	llmCallFatal                                  // payload build, marshal or request creation failure
)

// llmCallAccounting reports the HTTP attempts and cache hits of model calls.
type llmCallAccounting struct {
	Requests  int
	CacheHits int
}

func (a *llmCallAccounting) add(other llmCallAccounting) {
	a.Requests += other.Requests
	a.CacheHits += other.CacheHits
}

// cacheCorruption is one cache record discarded and removed during a call.
type cacheCorruption struct {
	Path   string
	Reason error
}

// reportReason renders the removed record's reason with any API key redacted,
// for phase audits.
func (c *cacheCorruption) reportReason(apiKey string) string {
	reason := ""
	if c.Reason != nil {
		reason = c.Reason.Error()
	}
	return redactError(reason, apiKey)
}

// windowCorruption converts a discarded cache record into the alignment
// audit's window-positioned form.
func windowCorruption(position int, c *cacheCorruption, apiKey string) CacheCorruption {
	return CacheCorruption{Window: position, Path: c.Path, Reason: c.reportReason(apiKey)}
}

// phaseCorruption converts a discarded cache record into the audit form of a
// post-window phase, which is not tied to a sliding window.
func phaseCorruption(c *cacheCorruption, apiKey string) CacheCorruption {
	return CacheCorruption{Window: -1, Path: c.Path, Reason: c.reportReason(apiKey)}
}

// redactedError keeps the original error reachable through errors.As/Is while
// its message has credentials removed.
type redactedError struct {
	message string
	cause   error
}

func (e *redactedError) Error() string { return e.message }
func (e *redactedError) Unwrap() error { return e.cause }

func redactWrapped(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	message := redactError(err.Error(), secret)
	if message == err.Error() {
		return err
	}
	return &redactedError{message: message, cause: err}
}

// llmCall is the outcome of one cached, schema-bound model question.
type llmCall[T any] struct {
	Value      T
	Record     *cacheRecord
	Accounting llmCallAccounting
	Corruption *cacheCorruption
	Retries    []string
	WriteErr   error
	Err        error
	Kind       llmCallErrorKind
}

// llmQuestion is the phase-specific input to askModel. cachePrefix includes
// the trailing dash of the cache file name.
type llmQuestion[T any] struct {
	source      string
	prompt      string
	schemaName  string
	schema      string
	view        any
	cachePrefix string
	recordIndex int
	errorPrefix string
	// cacheReadFatal keeps alignment's hard error on an unreadable cache
	// record; post-window phases have always treated such a record as a miss.
	cacheReadFatal bool
	validate       func(json.RawMessage) (T, error)
}

// chatRequest is one structured chat request handed to the transport port.
type chatRequest struct {
	schemaName string
	body       []byte
}

// chatPort sends one structured chat request and returns its attempt record.
// The bool reports whether a failed attempt may be retried.
type chatPort interface {
	send(ctx context.Context, req chatRequest) (*attemptRecord, bool, error)
}

// httpChatPort is the production adapter: postChat with the configured
// endpoint, API key and Engine HTTP client.
type httpChatPort struct {
	client   *http.Client
	endpoint string
	apiKey   string
}

func (p httpChatPort) send(ctx context.Context, req chatRequest) (*attemptRecord, bool, error) {
	return postChat(ctx, p.client, p.endpoint, p.apiKey, req.body)
}

// chatPortFor returns the configured test port or the production HTTP adapter.
func (e *Engine) chatPortFor(cfg config.LLMConfig) chatPort {
	if e.port != nil {
		return e.port
	}
	return httpChatPort{
		client:   e.clientFor(cfg),
		endpoint: strings.TrimRight(cfg.BaseURL, "/") + "/chat/completions",
		apiKey:   resolveAPIKey(cfg),
	}
}

// askModel asks the model one schema-bound question, answering from the cache
// when a validated record exists. It owns the request digest, cache file path,
// cache read/validation/touch/write cycle, retry loop, credential redaction,
// and attempt/cache-hit accounting. A corrupt or invalid cache record is
// removed and reported; a cache write failure never fails the call.
func askModel[T any](ctx context.Context, q llmQuestion[T], cfg config.LLMConfig, cacheDir string, port chatPort) llmCall[T] {
	var result llmCall[T]

	userContent, err := json.Marshal(q.view)
	if err != nil {
		result.Err = err
		result.Kind = llmCallFatal
		return result
	}
	payload, value, err := chatPayload(cfg, q.prompt, string(userContent), q.schemaName, q.schema)
	if err != nil {
		result.Err = err
		result.Kind = llmCallFatal
		return result
	}
	base := strings.TrimRight(cfg.BaseURL, "/")
	requestHash, err := requestDigest(q.source, base, value, cfg)
	if err != nil {
		result.Err = err
		result.Kind = llmCallFatal
		return result
	}
	key := cacheKey(requestHash)

	path := ""
	if cacheDir != "" {
		path = filepath.Join(cacheDir, q.cachePrefix+key[:16]+".json")
		record, readErr := readCacheRecord(path, requestHash)
		if readErr != nil {
			var corrupt *cacheCorruptError
			if errors.As(readErr, &corrupt) {
				result.Corruption = &cacheCorruption{Path: path, Reason: corrupt.cause}
				if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
					result.Err = fmt.Errorf("remove corrupt alignment cache %q: %w", filepath.Base(path), removeErr)
					result.Kind = llmCallCacheIO
					return result
				}
			} else if q.cacheReadFatal {
				result.Err = fmt.Errorf("read alignment cache %q: %w", filepath.Base(path), readErr)
				result.Kind = llmCallCacheIO
				return result
			}
		} else if record != nil {
			answer, validationErr := q.validate(record.Response)
			if validationErr != nil {
				result.Corruption = &cacheCorruption{Path: path, Reason: validationErr}
				if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
					result.Err = fmt.Errorf("remove corrupt alignment cache %q: %w", filepath.Base(path), removeErr)
					result.Kind = llmCallCacheIO
					return result
				}
			} else {
				record.CacheHit = true
				touchCacheRecord(ctx, path)
				result.Value = answer
				result.Record = record
				result.Accounting.CacheHits = 1
				return result
			}
		}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		result.Err = err
		result.Kind = llmCallFatal
		return result
	}
	apiKey := resolveAPIKey(cfg)
	record := &cacheRecord{RequestHash: requestHash, Index: q.recordIndex, Request: body}
	result.Record = record
	request := chatRequest{schemaName: q.schemaName, body: body}
	var lastErr error
	for attempt := 0; attempt <= cfg.Retries; attempt++ {
		if err := ctx.Err(); err != nil {
			result.Err = err
			result.Kind = llmCallContext
			return result
		}
		result.Accounting.Requests++
		rec, retryable, err := port.send(ctx, request)
		if rec == nil && !retryable && err != nil {
			// Request creation failure (bad endpoint, invalid URL) is fatal.
			result.Err = err
			result.Kind = llmCallFatal
			return result
		}
		if rec == nil {
			rec = &attemptRecord{}
		}
		if err == nil {
			answer, invalid := q.validate(json.RawMessage(rec.Content))
			if invalid == nil {
				record.Attempts = append(record.Attempts, *rec)
				record.Response = json.RawMessage(rec.Content)
				if path != "" {
					if writeErr := writeCacheRecord(path, record); writeErr != nil {
						// The answer stays valid when the cache cannot be written.
						result.WriteErr = writeErr
						logger.Component("llm_alignment").Debug(ctx, "cache_write_failed", "Failed to write alignment cache",
							zap.String("path", path), zap.Error(writeErr))
					}
				}
				result.Value = answer
				return result
			}
			err, retryable = invalid, true
		}
		record.Attempts = append(record.Attempts, *rec)
		if ctx.Err() != nil {
			result.Err = ctx.Err()
			result.Kind = llmCallContext
			return result
		}
		redacted := redactError(err.Error(), apiKey)
		record.Attempts[len(record.Attempts)-1].Error = redacted
		if retryable {
			result.Retries = append(result.Retries, redacted)
		}
		lastErr = redactWrapped(err, apiKey)
		if !retryable {
			break
		}
	}
	if ctx.Err() != nil {
		result.Err = ctx.Err()
		result.Kind = llmCallContext
	} else {
		result.Err = lastErr
		if q.errorPrefix != "" && result.Err != nil {
			result.Err = fmt.Errorf("%s: %w", q.errorPrefix, result.Err)
		}
		result.Kind = llmCallDegradable
	}
	return result
}
