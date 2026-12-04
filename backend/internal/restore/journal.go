package restore

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"

	"vpn-sub/internal/backup"
)

const (
	journalName = "switch.json"
	journalNext = "switch.next"
	holdingName = "rollback"
	controlPath = ".restore/" + controlDirectory
	stagingPath = controlPath + "/" + transferName + "/" + backup.StagedCandidateDirectory
	holdingPath = controlPath + "/" + holdingName
	prodDB      = "app-prod.db"
)

var ErrSwitchUnresolved = errors.New("恢复切换尚未确认，请检查部署日志")

type switchStep func(string, func() error) error

type switchPhase string

const (
	journalPrepared  switchPhase = "prepared"
	journalCommitted switchPhase = "committed"
	journalReverted  switchPhase = "rolled_back"
)

type switchItem struct {
	live, staged string
	directory    bool
}

var switchItems = [...]switchItem{
	{live: prodDB, staged: "app.db"},
	{live: "contents", staged: "contents", directory: true},
	{live: "public", staged: "public", directory: true},
}

type generationOwners struct {
	Original uint64 `json:"original_inode"`
	Incoming uint64 `json:"candidate_inode"`
}

type switchJournal struct {
	Format    int                `json:"format"`
	Operation string             `json:"operation_id"`
	Revision  string             `json:"candidate_revision"`
	Phase     switchPhase        `json:"phase"`
	Moves     int                `json:"moves"`
	Owners    []generationOwners `json:"owners"`
}

func (j switchJournal) valid() bool {
	if j.Format != 1 || !validID(j.Operation) || !validID(j.Revision) || len(j.Owners) != len(switchItems) ||
		j.Owners[0].Incoming == 0 || j.Moves < 0 || j.Moves > 2*len(switchItems) {
		return false
	}
	switch j.Phase {
	case journalPrepared, journalReverted:
	case journalCommitted:
		if j.Moves != 2*len(switchItems) {
			return false
		}
	default:
		return false
	}
	seen := make(map[uint64]bool)
	for _, owner := range j.Owners {
		for _, id := range []uint64{owner.Original, owner.Incoming} {
			if id == 0 {
				continue
			}
			if seen[id] {
				return false
			}
			seen[id] = true
		}
	}
	return true
}

func readJournal(root *os.Root) (switchJournal, error) {
	var j switchJournal
	if err := readControlJSON(root, journalName, &j); err != nil {
		return switchJournal{}, err
	}
	if !j.valid() {
		return switchJournal{}, ErrSwitchUnresolved
	}
	return j, nil
}

func (s *Switcher) writeJournal(control *os.Root, j switchJournal, stage string) error {
	return writeControlJSON(control, journalName, journalNext, j, func(point string, action func() error) error {
		return s.step(stage+"/"+point, action)
	})
}

func (s *Switcher) step(name string, action func() error) error {
	run := s.inject
	if run == nil {
		run = func(_ string, action func() error) error { return action() }
	}
	if err := run(name, action); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// CheckIdle 在应急写入前再次检查切换记录及未完成的提交受理。
func CheckIdle(dataDir string) (retErr error) {
	root, err := openControl(dataDir, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.Join(ErrSwitchUnresolved, err)
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	if _, err := root.Lstat(journalName); !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(ErrSwitchUnresolved, err)
	}
	r, err := readWindow(root)
	if err != nil || r.Phase == switching {
		return errors.Join(ErrSwitchUnresolved, err)
	}
	return emptyHolding(root)
}

func emptyHolding(control *os.Root) error {
	if err := privateSwitchDir(control, holdingName); err != nil {
		return err
	}
	entries, err := fs.ReadDir(control.FS(), holdingName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || len(entries) != 0 {
		return errors.Join(ErrSwitchUnresolved, err)
	}
	return nil
}

func privateSwitchDir(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || info.Mode() != os.ModeDir|0o700 {
		return errors.Join(ErrSwitchUnresolved, err)
	}
	return nil
}

func checkSwitchDirectories(control *os.Root) error {
	for _, dir := range []string{holdingName, transferName, path.Join(transferName, backup.StagedCandidateDirectory)} {
		if err := privateSwitchDir(control, dir); err != nil {
			return err
		}
	}
	entries, err := fs.ReadDir(control.FS(), holdingName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case prodDB, "contents", "public":
		default:
			return ErrSwitchUnresolved
		}
	}
	return nil
}

func entryOwner(root *os.Root, name string, directory bool) (uint64, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if directory && !info.IsDir() || !directory && !info.Mode().IsRegular() {
		return 0, ErrSwitchUnresolved
	}
	top, err := root.Stat(".")
	if err != nil {
		return 0, err
	}
	return volumeInode(info, top)
}

func syncPath(root *os.Root, name string) error {
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func (s *Switcher) move(root *os.Root, from, to string, item switchItem, id uint64, label string) error {
	source, err := entryOwner(root, from, item.directory)
	target, targetErr := entryOwner(root, to, item.directory)
	if err := errors.Join(err, targetErr); err != nil {
		return err
	}
	if source != id || id == 0 || target != 0 {
		return ErrSwitchUnresolved
	}
	if err := s.step(label+"/rename", func() error { return root.Rename(from, to) }); err != nil {
		return err
	}
	for _, name := range []string{path.Dir(from), path.Dir(to)} {
		if err := s.step(label+"/directory_sync/"+name, func() error { return syncPath(root, name) }); err != nil {
			return err
		}
	}
	return nil
}
