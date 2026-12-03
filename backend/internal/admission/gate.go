// Package admission 协调业务操作与整站快照的准入及排空。
package admission

import (
	"context"
	"errors"
	"sync"
)

var ErrPaused = errors.New("业务暂时暂停，请稍后重试")

type scope uint8

const (
	business scope = iota
	files
	rotation
	scopeCount
)

type Gate struct {
	mu          sync.Mutex
	active      [scopeCount]int
	change      chan struct{}
	draining    chan struct{}
	paused      bool
	maintenance bool
	fixed       bool
}

func New() *Gate { return &Gate{change: make(chan struct{}), draining: make(chan struct{})} }

type leaseKey struct{ scope }

type lease struct {
	gate  *Gate
	live  bool
	drain <-chan struct{}
}

func (g *Gate) Business(ctx context.Context) (context.Context, func(), error) {
	return g.enter(ctx, business, false, false, false)
}

// Background 等待维护结束，适用于必须继续处理的已排队任务。
func (g *Gate) Background(ctx context.Context) (context.Context, func(), error) {
	return g.enter(ctx, business, true, false, false)
}

// FinishQueued 允许邮件结果 writer 在排空时处理已生成的结果，包括清空正在等待的写入屏障。
func (g *Gate) FinishQueued(ctx context.Context) (func(), error) {
	_, release, err := g.enter(ctx, business, true, true, false)
	return release, err
}

func (g *Gate) Files(ctx context.Context) (context.Context, func(), error) {
	return g.enter(ctx, files, true, false, false)
}

func (g *Gate) Rotation(ctx context.Context) (func(), error) {
	_, release, err := g.enter(ctx, rotation, true, false, false)
	return release, err
}

// Fork 在提交时取得独立业务租约，后台任务在 HTTP 返回后仍参与排空。
func (g *Gate) Fork(ctx context.Context) (context.Context, func(), error) {
	return g.enter(ctx, business, false, false, true)
}

func (g *Gate) enter(ctx context.Context, kind scope, wait, finishQueued, fork bool) (context.Context, func(), error) {
	if g == nil {
		return ctx, func() {}, ctx.Err()
	}
	for {
		if err := ctx.Err(); err != nil {
			return ctx, nil, err
		}
		g.mu.Lock()
		if !fork && g.inherited(ctx, kind) {
			g.mu.Unlock()
			return ctx, func() {}, nil
		}
		admitted := g.inherited(ctx, business) || g.inherited(ctx, files)
		blocked := g.paused && ((g.maintenance && !admitted && !(finishQueued && !g.fixed)) ||
			(!g.maintenance && kind != business))
		if !blocked {
			l := &lease{gate: g, live: true, drain: g.draining}
			g.active[kind]++
			g.mu.Unlock()
			return context.WithValue(ctx, leaseKey{kind}, l), func() {
				g.mu.Lock()
				defer g.mu.Unlock()
				if l.live {
					l.live = false
					g.active[kind]--
					g.notify()
				}
			}, nil
		}
		changed := g.change
		g.mu.Unlock()
		if !wait {
			return ctx, nil, ErrPaused
		}
		select {
		case <-ctx.Done():
			return ctx, nil, ctx.Err()
		case <-changed:
		}
	}
}

// 调用方持有 mu。关联上下文可能比原请求活得更久，因此同时核对租约仍有效。
func (g *Gate) inherited(ctx context.Context, kind scope) bool {
	l, _ := ctx.Value(leaseKey{kind}).(*lease)
	return l != nil && l.gate == g && l.live
}

func (g *Gate) notify() {
	close(g.change)
	g.change = make(chan struct{})
}

// DrainSignal 通知已准入的长传输结束。在线快照不触发此信号。
func DrainSignal(ctx context.Context) <-chan struct{} {
	if l, _ := ctx.Value(leaseKey{business}).(*lease); l != nil {
		return l.drain
	}
	return nil
}

// Pause 关闭指定准入并返回恢复函数和可取消的排空函数。
func (g *Gate) Pause(maintenance bool) (resume func(), drain func(context.Context) error, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.paused {
		return nil, nil, ErrPaused
	}
	g.paused, g.maintenance = true, maintenance
	if maintenance {
		close(g.draining)
	}
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if maintenance {
			g.draining = make(chan struct{})
		}
		g.paused, g.maintenance, g.fixed = false, false, false
		g.notify()
	}), g.drain, nil
}

func (g *Gate) drain(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		g.mu.Lock()
		if g.active[files]+g.active[rotation] == 0 && (!g.maintenance || g.active[business] == 0) {
			g.fixed = true
			g.mu.Unlock()
			return nil
		}
		changed := g.change
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}
