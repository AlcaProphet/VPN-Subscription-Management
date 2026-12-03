package admission

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func TestMaintenanceDrainsTheWholeBackgroundOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := New()
		ctx, endRequest, err := g.Business(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		bg, endTask, err := g.Fork(ctx)
		if err != nil {
			t.Fatal(err)
		}
		endRequest()
		resume, drain, err := g.Pause(true)
		if err != nil {
			t.Fatal(err)
		}
		defer resume()
		drained := make(chan error, 1)
		go func() { drained <- drain(t.Context()) }()
		file, endFile, err := g.Files(bg)
		if err != nil {
			t.Fatalf("已准入操作无法收尾: %v", err)
		}
		_, endNested, err := g.Files(file)
		if err != nil {
			t.Fatalf("嵌套领域操作无法复用租约: %v", err)
		}
		endNested()
		endFile()
		synctest.Wait()
		select {
		case <-drained:
			t.Fatal("后台暂未结束，排空提前完成")
		default:
		}
		if _, _, err := g.Business(context.WithoutCancel(ctx)); !errors.Is(err, ErrPaused) {
			t.Fatalf("已结束请求的上下文仍可绕过维护: %v", err)
		}
		endTask()
		if err := <-drained; err != nil {
			t.Fatal(err)
		}
		persisted := make(chan struct{})
		go func() {
			end, err := g.FinishQueued(t.Context())
			if err == nil {
				end()
			}
			close(persisted)
		}()
		synctest.Wait()
		select {
		case <-persisted:
			t.Fatal("文件固定阶段开放了邮件结果写入")
		default:
		}
		resume()
		<-persisted
	})
}
