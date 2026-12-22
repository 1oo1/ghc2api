package copilot

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// githubDenial 保留 OAuth 端点的拒绝来源及原始 HTTP 错误。
type githubDenial struct {
	*upstreamError
}

func (e *githubDenial) Unwrap() error { return e.upstreamError }

func isGitHubDenial(err error) bool {
	var denial *githubDenial
	return errors.As(err, &denial)
}

type githubBackoff struct {
	mu    sync.Mutex
	until time.Time
	err   *githubDenial
}

func (b *githubBackoff) blocked(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if time.Now().Before(b.until) {
		return b.err
	}
	b.err = nil
	return nil
}

// noteDenial 只处理两个 Copilot OAuth 端点已完整读出的响应。
func (b *githubBackoff) noteDenial(ctx context.Context, res *http.Response, body []byte) *githubDenial {
	if res.StatusCode != http.StatusForbidden && res.StatusCode != http.StatusTooManyRequests {
		return nil
	}
	if !explicitGitHubDenial(res.Header, body) {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if ctx.Err() != nil {
		return nil
	}
	denial := &githubDenial{&upstreamError{res.StatusCode, body, res.Header.Clone()}}
	now := time.Now()
	if !now.Before(b.until) {
		b.until = now.Add(githubBackoffDuration(res.Header, now))
		b.err = denial
	}
	return denial
}

func explicitGitHubDenial(header http.Header, body []byte) bool {
	var message string
	mediaType, _, _ := mime.ParseMediaType(header.Get("Content-Type"))
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) == nil {
		if !decodeJSONString(fields["message"], &message) {
			return false
		}
	} else if mediaType == "text/plain" && firstByte(body) != '{' && firstByte(body) != '[' && firstByte(body) != '"' {
		message = string(body)
	} else {
		return false
	}
	message = strings.ToLower(beforeRequestEcho(message))
	for _, phrase := range []string{
		"for more on scraping github",
		"github terms of service",
		"review our terms of service",
		"api rate limit exceeded",
		"you have exceeded a secondary rate limit",
	} {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	return false
}

func githubBackoffDuration(header http.Header, now time.Time) time.Duration {
	const minimum, maximum = time.Minute, 24 * time.Hour
	retry := strings.TrimSpace(header.Get("Retry-After"))
	if retry != "" && strings.Trim(retry, "0123456789") == "" {
		// 纯十进制非负数解析溢出时直接夹到上限，先夹秒数再换算。
		seconds, err := strconv.ParseUint(retry, 10, 64)
		if err != nil || seconds > uint64(maximum/time.Second) {
			return maximum
		}
		return max(minimum, time.Duration(seconds)*time.Second)
	}
	if date, err := http.ParseTime(retry); err == nil {
		return min(maximum, max(minimum, date.Sub(now)))
	}
	if strings.TrimSpace(header.Get("X-RateLimit-Remaining")) == "0" {
		if reset, err := strconv.ParseInt(strings.TrimSpace(header.Get("X-RateLimit-Reset")), 10, 64); err == nil {
			switch {
			case reset > now.Add(maximum).Unix():
				return maximum
			case reset > now.Unix():
				return max(minimum, time.Unix(reset, 0).Sub(now))
			}
		}
	}
	return time.Hour
}
