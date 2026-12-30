package fxtwitter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"sync"
	"syscall"
	"time"
)

const (
	maxConcurrency = 3
	sourceTimeout  = 30 * time.Second
	maxRetries     = 2
)

// 全部配置代次、手动查询及定时任务共享，分页和退避也计入单个来源的预算。
var slots = make(chan struct{}, maxConcurrency)
var starts struct {
	sync.Mutex
	next         time.Time
	limitedUntil time.Time
}

func beginFetch(ctx context.Context) (context.Context, func(), error) {
	select {
	case slots <- struct{}{}:
		ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
		return ctx, func() { cancel(); <-slots }, nil
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

func wait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return ctx.Err()
	}
}

// 在实际发起请求时分配下个时间槽，排队期间响应取消或新的限流信号。
func waitStart(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		starts.Lock()
		if time.Now().Before(starts.limitedUntil) {
			starts.Unlock()
			return errLimited
		}
		delay := time.Until(starts.next)
		if delay <= 0 {
			starts.next = time.Now().Add(300*time.Millisecond + rand.N(200*time.Millisecond))
		}
		starts.Unlock()
		if delay <= 0 {
			return nil
		}
		if err := wait(ctx, delay); err != nil {
			return err
		}
	}
}

var errLimited = errors.New("FxTwitter HTTP 429，接口限流，请稍后再试")

func apiError(code int, retryAfter string) error {
	switch code {
	case 404:
		return ErrNotFound
	case 429:
		until := time.Now().Add(30 * time.Second)
		if sec, err := strconv.ParseUint(retryAfter, 10, 32); err == nil {
			until = time.Now().Add(time.Duration(sec) * time.Second)
		} else if at, err := http.ParseTime(retryAfter); err == nil {
			until = at
		}
		starts.Lock()
		if until.After(starts.limitedUntil) {
			starts.limitedUntil = until
		}
		starts.Unlock()
		return errLimited
	}
	return fmt.Errorf("FxTwitter HTTP %d", code)
}

func retryable(code int, err error, attempt int) bool {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return attempt == 0
	}
	switch code {
	case 404, 500, 502, 503, 504:
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.ECONNREFUSED)
}

// 仅重试时间线当前页。单帖链接直接使用 Vx 回退，429 由共享冷却控制。
func (c *Client) timelinePage(ctx context.Context, endpoint, user string, page int, attempts *[]string) (map[string]any, error) {
	start := time.Now()
	for n := 0; ; n++ {
		if err := waitStart(ctx); err != nil {
			return nil, err
		}
		data, code, err := c.fetchJSON(ctx, endpoint)
		*attempts = append(*attempts, fmt.Sprintf("fx:p%d:%d", page, code))
		if err == nil {
			if n > 0 {
				slog.InfoContext(ctx, fmt.Sprintf("Fx @%s 第 %d 页重试 %d 次后恢复", user, page, n), "attempts", n+1, "status", code, "elapsed_ms", time.Since(start).Milliseconds())
			}
			return data, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if n >= maxRetries || !retryable(code, err, n) {
			return nil, err
		}
		delay := 500*time.Millisecond + rand.N(500*time.Millisecond)
		if n > 0 {
			delay = 1500*time.Millisecond + rand.N(time.Second)
		}
		if end, ok := ctx.Deadline(); ok && time.Until(end) < delay+time.Second {
			return nil, err
		}
		slog.DebugContext(ctx, fmt.Sprintf("Fx @%s 第 %d 页请求失败，准备重试", user, page), "status", code, "attempt", n+1, "delay_ms", delay.Milliseconds())
		if err := wait(ctx, delay); err != nil {
			return nil, err
		}
	}
}
