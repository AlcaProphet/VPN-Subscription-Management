package providertraffic

import (
	"context"
	"errors"
	"fmt"

	"vpn-sub/internal/store"
)

// CollectionTaskStatus 是服务生命周期内的手动任务状态。
type CollectionTaskStatus string

const (
	TaskQueued    CollectionTaskStatus = "queued"
	TaskRunning   CollectionTaskStatus = "running"
	TaskSucceeded CollectionTaskStatus = "succeeded"
	TaskFailed    CollectionTaskStatus = "failed"
	TaskDiscarded CollectionTaskStatus = "discarded"

	// 仅保留最近完成的任务供页面查询，采集快照另存于 SQLite。
	maxCompletedTasks = 256
)

var ErrCollectionTaskNotFound = errors.New("未找到该采集任务")

// CollectionTask 关联一次受理和当时的主机编辑修订。Result 仅含已提交的本次结果。
type CollectionTask struct {
	ID           string
	HostID       string
	Provider     Provider
	EditRevision string
	Status       CollectionTaskStatus
	Result       Result
}

// SubmitHostRefresh 校验并受理手动采集。受理后的任务使用服务上下文。
func (c *Collector) SubmitHostRefresh(ctx context.Context, provider Provider, id, editRevision string) (CollectionTask, error) {
	c.settingsMu.Lock()
	defer c.settingsMu.Unlock()
	if err := store.CheckTakeover(ctx, c.svc.store.DB()); err != nil {
		return CollectionTask{}, err
	}
	key := hostKey{provider: provider, id: id}
	binding, err := c.resolveBinding(ctx, key)
	if err != nil {
		return CollectionTask{}, err
	}
	if editRevision == "" || editRevision != binding.EditRevision {
		return CollectionTask{}, ErrRevisionConflict
	}
	taskID, err := generateRevision()
	if err != nil {
		return CollectionTask{}, fmt.Errorf("生成采集任务标识失败: %w", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return CollectionTask{}, err
	}
	if !c.running || c.root.Err() != nil {
		return CollectionTask{}, ErrCollectorUnavailable
	}
	state := c.stateFor(key)
	if current := state.task; current != nil {
		if current.task.EditRevision != editRevision || current.generation != state.generation {
			return CollectionTask{}, ErrCollectorBusy
		}
		return *current.task, nil
	}

	task := &CollectionTask{ID: taskID, HostID: id, Provider: provider, EditRevision: editRevision, Status: TaskQueued}
	manual := &manualCollection{revision: revisionFor(binding), task: task, generation: state.generation}
	manual.revision.edit = editRevision
	c.tasks[task.ID] = task
	state.task = manual
	if !state.busy {
		c.launchChain(c.root, key, triggerManual, manual, state)
	}
	return *task, nil
}

// HostRefreshTask 返回与请求的主机、编辑修订和任务 ID 相匹配的本地状态。
func (c *Collector) HostRefreshTask(provider Provider, id, editRevision, taskID string) (CollectionTask, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	task := c.tasks[taskID]
	if task == nil || task.Provider != provider || task.HostID != id || task.EditRevision != editRevision {
		return CollectionTask{}, ErrCollectionTaskNotFound
	}
	return *task, nil
}

func (c *Collector) completeTask(manual *manualCollection, result Result, err error) {
	task := manual.task
	task.Result = result
	switch {
	case err != nil && expectedChainError(err):
		task.Status = TaskDiscarded
	case err != nil || result.Status == ResultError:
		task.Status = TaskFailed
	default:
		task.Status = TaskSucceeded
	}
	if len(c.completedTasks) == maxCompletedTasks {
		delete(c.tasks, c.completedTasks[0])
		c.completedTasks = c.completedTasks[1:]
	}
	c.completedTasks = append(c.completedTasks, task.ID)
}
