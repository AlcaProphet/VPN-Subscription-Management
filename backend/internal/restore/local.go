//go:build linux || darwin

package restore

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"vpn-sub/internal/store"
)

const (
	socketName   = "ops.sock"
	localTimeout = 10 * time.Second
)

type localReply struct {
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}

// socketAddress 缩短传给内核的路径。实际 socket 始终位于已验证的私有目录内。
func socketAddress(root *os.Root) (string, func() error, error) {
	dir, err := filepath.Abs(root.Name())
	if err != nil {
		return "", nil, err
	}
	name := filepath.Join(dir, socketName)
	if len(name) < len(syscall.RawSockaddrUnix{}.Path) {
		return name, func() error { return nil }, nil
	}
	if runtime.GOOS == "linux" {
		// Linux 可直接借用目录描述符，即使根文件系统只读。
		fd, err := root.Open(".")
		if err != nil {
			return "", nil, err
		}
		alias := fmt.Sprintf("/proc/self/fd/%d", fd.Fd())
		if _, err := os.Stat(alias); err == nil {
			return filepath.Join(alias, socketName), fd.Close, nil
		}
		if err := fd.Close(); err != nil {
			return "", nil, err
		}
	}
	// macOS 的 /dev/fd 不能作为目录访问。私有别名只用于本次绑定或连接。
	tmp, err := os.MkdirTemp("/tmp", "vpn-sub-restore-")
	if err != nil {
		return "", nil, err
	}
	alias := filepath.Join(tmp, "control")
	if err := os.Symlink(dir, alias); err != nil {
		return "", nil, errors.Join(err, os.Remove(tmp))
	}
	return filepath.Join(alias, socketName), func() error {
		return errors.Join(os.Remove(alias), os.Remove(tmp))
	}, nil
}

// RunLocalCommand 通过应用私有 socket 联系运行中的服务，
// 由命令入口将操作码交付到标准输出。
func RunLocalCommand(ctx context.Context, dataDir, action string) (_ string, retErr error) {
	switch action {
	case "open", "issue", "reauthorize", "close":
	default:
		return "", errors.New("用法: server restore open|issue|reauthorize|close")
	}
	root, err := openControl(dataDir, false)
	if err != nil {
		return "", errors.New("无法连接 Production 恢复控制，请确认服务在运行并使用实际服务身份")
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	info, err := root.Lstat(socketName)
	if err != nil || info.Mode() != os.ModeSocket|0o600 {
		return "", errors.New("Production 恢复控制未运行或 socket 权限不正确")
	}
	name, release, err := socketAddress(root)
	if err != nil {
		return "", errors.New("无法定位 Production 恢复控制 socket")
	}
	defer func() { retErr = errors.Join(retErr, release()) }()
	dialer := net.Dialer{Timeout: localTimeout}
	conn, err := dialer.DialContext(ctx, "unix", name)
	if err != nil {
		return "", errors.New("无法连接运行中的 Production 恢复控制")
	}
	defer func() { retErr = errors.Join(retErr, conn.Close()) }()
	if !samePeerUID(conn.(*net.UnixConn)) {
		return "", errors.New("Production 恢复控制 socket 的服务身份不匹配")
	}
	if err := conn.SetDeadline(time.Now().Add(localTimeout)); err != nil {
		return "", err
	}
	if _, err := io.WriteString(conn, action+"\n"); err != nil {
		return "", err
	}
	var reply localReply
	if err := json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&reply); err != nil {
		return "", errors.New("恢复控制未确认结果，请核对窗口状态后重新发码")
	}
	if reply.Error != "" {
		return "", errors.New(reply.Error)
	}
	return reply.Code, nil
}

// ListenLocal 保证同卷只有一个控制进程可受理本地命令。异常退出遗留的
// socket 只有重新取得进程锁后才会替换，窗口记录由同一服务继续使用。
func (s *Window) ListenLocal() (func() error, error) {
	if s.mode != "prod" || s.store == nil {
		return func() error { return nil }, nil
	}
	root, err := openControl(s.dataDir, true)
	if err != nil {
		return nil, err
	}
	lock, err := root.OpenFile("instance.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	closeLock := func() error { return errors.Join(lock.Close(), root.Close()) }
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(ErrWindowBusy, err, closeLock())
	}
	if info, err := root.Lstat(socketName); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.Join(ErrWindowRecord, closeLock())
		}
		if err := root.Remove(socketName); err != nil {
			return nil, errors.Join(err, closeLock())
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errors.Join(err, closeLock())
	}
	name, release, err := socketAddress(root)
	if err != nil {
		return nil, errors.Join(err, closeLock())
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: name, Net: "unix"})
	if err != nil {
		return nil, errors.Join(err, release(), closeLock())
	}
	// 绑定时的短路径可能已经删除，退出时经真实目录清理 socket。
	listener.SetUnlinkOnClose(false)
	if err := errors.Join(release(), root.Chmod(socketName, 0o600)); err != nil {
		return nil, errors.Join(err, listener.Close(), root.Remove(socketName), closeLock())
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := listener.AcceptUnix()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					s.log.Error("恢复命令监听失败", "err", err)
				}
				return
			}
			s.handleLocal(ctx, conn)
		}
	})
	wg.Go(func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				s.mu.Lock()
				err := s.withRecord(func(root *os.Root, _ windowRecord, now time.Time) error {
					if root == nil {
						return nil
					}
					_, err := scanTerminalResults(root, now, nil)
					return err
				})
				s.mu.Unlock()
				if err != nil {
					s.log.Warn("恢复控制记录检查失败", "err", err)
				}
			}
		}
	})
	return func() error {
		cancel()
		err := listener.Close()
		wg.Wait()
		return errors.Join(err, root.Remove(socketName), closeLock())
	}, nil
}

func (s *Window) handleLocal(ctx context.Context, conn *net.UnixConn) {
	defer func() {
		if err := conn.Close(); err != nil {
			s.log.Warn("关闭恢复命令连接失败", "err", err)
		}
	}()
	if !samePeerUID(conn) {
		return
	}
	if err := conn.SetDeadline(time.Now().Add(localTimeout)); err != nil {
		return
	}
	action, err := bufio.NewReader(io.LimitReader(conn, 64)).ReadString('\n')
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, localTimeout)
	defer cancel()
	code, err := s.command(ctx, strings.TrimSuffix(action, "\n"))
	reply := localReply{Code: code}
	if err != nil {
		reply.Error = ErrWindowRecord.Error()
		for _, known := range []error{ErrWindowUnavailable, ErrWindowBusy, ErrOperationState} {
			if errors.Is(err, known) {
				reply.Error = known.Error()
			}
		}
		if errors.Is(err, store.ErrSetupData) {
			reply.Error = err.Error()
		}
	}
	if err := json.NewEncoder(conn).Encode(reply); err != nil {
		s.log.Warn("恢复命令结果交付失败", "err", err)
	}
}
