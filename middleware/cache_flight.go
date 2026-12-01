package middleware

import (
	"context"
	"sync"
)

// cacheFlightCall 表示一个执行中的同 key 并发合并调用。
// 内部使用独立于单个调用方的 flightCtx（保留 ctx.Value，但与首个调用方的 cancel/deadline 解耦）：
//   - 只要还有至少一个等待者存活，首个调用方超时/取消不会级联中断同 key 的其他并发请求；
//   - 当全部等待者均取消时，自动取消 flightCtx，避免底层查询 goroutine 泄漏。
type cacheFlightCall[T any] struct {
	done     chan struct{}
	val      T
	raw      []byte
	err      error
	panicVal any
	panicked bool

	mu      sync.Mutex
	waiters int
	cancel  context.CancelFunc
}

// cacheFlightGroup 按缓存键合并并发读请求，提供 context 隔离与共享状态标记
type cacheFlightGroup[T any] struct {
	mu    sync.Mutex
	calls map[string]*cacheFlightCall[T]
}

func newCacheFlightGroup[T any]() *cacheFlightGroup[T] {
	return &cacheFlightGroup[T]{}
}

// do 合并同 key 并发请求；shared 为 true 表示结果被多个调用方共享，上层需返回独立副本以避免共享可变引用
func (g *cacheFlightGroup[T]) do(
	ctx context.Context,
	key string,
	fn func(context.Context) (T, []byte, error),
) (val T, raw []byte, err error, shared bool) {
	if err := ctx.Err(); err != nil {
		return val, nil, err, false
	}

	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*cacheFlightCall[T])
	}
	if call, ok := g.calls[key]; ok {
		call.mu.Lock()
		if call.waiters > 0 {
			call.waiters++
			call.mu.Unlock()
			g.mu.Unlock()
			return g.wait(ctx, key, call, true)
		}
		call.mu.Unlock()
	}

	flightCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	call := &cacheFlightCall[T]{
		done:    make(chan struct{}),
		waiters: 1,
		cancel:  cancel,
	}
	g.calls[key] = call
	g.mu.Unlock()

	go func() {
		defer func() {
			if r := recover(); r != nil {
				call.panicked = true
				call.panicVal = r
			}
			g.mu.Lock()
			if g.calls[key] == call {
				delete(g.calls, key)
			}
			g.mu.Unlock()
			call.cancel()
			close(call.done)
		}()
		call.val, call.raw, call.err = fn(flightCtx)
	}()

	return g.wait(ctx, key, call, false)
}

func (g *cacheFlightGroup[T]) wait(
	ctx context.Context,
	key string,
	call *cacheFlightCall[T],
	shared bool,
) (val T, raw []byte, err error, isShared bool) {
	select {
	case <-call.done:
		if call.panicked {
			panic(call.panicVal)
		}
		return call.val, call.raw, call.err, shared
	case <-ctx.Done():
		call.mu.Lock()
		call.waiters--
		shouldCancel := call.waiters == 0
		call.mu.Unlock()
		if shouldCancel {
			g.mu.Lock()
			if g.calls[key] == call {
				delete(g.calls, key)
			}
			g.mu.Unlock()
			call.cancel()
		}
		return val, nil, ctx.Err(), false
	}
}
