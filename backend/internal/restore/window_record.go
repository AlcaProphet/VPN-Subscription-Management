package restore

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"vpn-sub/internal/backup"
)

const (
	controlDirectory = "control"
	recordName       = "window.json"
	recordNext       = "window.next"
	transferName     = "transfer"
	resultPrefix     = "result-"
	resultSuffix     = ".json"
)

type phase string

const (
	authorized phase = "authorized"
	receiving  phase = "receiving"
	validating phase = "validating"
	prepared   phase = "prepared"
	switching  phase = "switching"
	canceled   phase = "canceled"
	expired    phase = "expired"
	succeeded  phase = "succeeded"
	rolledBack phase = "rolled_back"
)

type windowRecord struct {
	Format         int                  `json:"format"`
	ID             string               `json:"window_id"`
	Until          time.Time            `json:"window_until"`
	Closed         time.Time            `json:"closed_at,omitempty"`
	Code           string               `json:"code_digest,omitempty"`
	CodeUntil      time.Time            `json:"code_until,omitempty"`
	Operation      string               `json:"operation_id,omitempty"`
	Phase          phase                `json:"phase,omitempty"`
	Grant          string               `json:"grant_digest,omitempty"`
	Audience       string               `json:"audience,omitempty"`
	Failure        string               `json:"failure,omitempty"`
	Candidate      stagedAuthentication `json:"candidate,omitempty"`
	OIDC           *oidcAttempt         `json:"oidc_attempt,omitempty"`
	Proof          *oidcProof           `json:"oidc_proof,omitempty"`
	SwitchRevision string               `json:"switch_revision,omitempty"`
}

func (r windowRecord) valid() bool {
	if r.Format != 1 || !validID(r.ID) || r.Until.IsZero() ||
		r.Closed.After(r.Until) && r.Phase != succeeded && r.Phase != rolledBack {
		return false
	}
	if (r.Code == "") != r.CodeUntil.IsZero() || r.Code != "" && !validDigest(r.Code) ||
		(r.Grant == "") != (r.Audience == "") || r.Grant != "" && !validDigest(r.Grant) {
		return false
	}
	if r.OIDC != nil || r.Proof != nil {
		if r.Phase != prepared || r.Candidate.Local || !r.Candidate.OIDC || r.Grant == "" || r.OIDC != nil && r.Proof != nil {
			return false
		}
		if r.OIDC != nil && !r.OIDC.valid(r.Until) {
			return false
		}
		if r.Proof != nil && (!r.Proof.valid() || r.Proof.Until.IsZero() || r.Proof.Until.After(r.Until)) {
			return false
		}
	}
	if r.Operation == "" {
		return r.Phase == "" && r.Grant == ""
	}
	if !validID(r.Operation) {
		return false
	}
	if r.SwitchRevision != "" && (r.Phase != switching || !validID(r.SwitchRevision)) {
		return false
	}
	switch r.Phase {
	case authorized, receiving, validating, prepared, switching:
		return r.Closed.IsZero()
	case canceled, expired, succeeded, rolledBack:
		return !r.Closed.IsZero()
	default:
		return false
	}
}

func validID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id.String() == value && id != uuid.Nil
}

func validDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func (r windowRecord) digest(purpose, secret string) string {
	sum := sha256.Sum256([]byte(r.ID + ":" + purpose + ":" + secret))
	return hex.EncodeToString(sum[:])
}

func (r windowRecord) matches(stored, purpose, secret string) bool {
	return subtle.ConstantTimeCompare([]byte(stored), []byte(r.digest(purpose, secret))) == 1
}

func openControl(dataDir string, create bool) (_ *os.Root, retErr error) {
	base := filepath.Join(dataDir, ".restore")
	open := backup.OpenPrivateDirectory
	if create {
		open = backup.OpenRestoreDirectory
		base = dataDir
	}
	root, err := open(base)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	if create {
		if err := root.Mkdir(controlDirectory, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if err := syncDirectory(root); err != nil {
			return nil, err
		}
		data, err := os.OpenRoot(dataDir)
		if err != nil {
			return nil, err
		}
		if err := errors.Join(syncDirectory(data), data.Close()); err != nil {
			return nil, err
		}
	}
	return backup.OpenPrivateDirectory(filepath.Join(root.Name(), controlDirectory))
}

func readWindow(root *os.Root) (windowRecord, error) {
	record, err := readRecord(root, recordName)
	if errors.Is(err, os.ErrNotExist) {
		if _, err := root.Lstat(transferName); !errors.Is(err, os.ErrNotExist) {
			return windowRecord{}, ErrWindowRecord
		}
		return windowRecord{}, nil
	}
	return record, err
}

func readRecord(root *os.Root, name string) (_ windowRecord, retErr error) {
	var record windowRecord
	if err := readControlJSON(root, name, &record); err != nil {
		return windowRecord{}, err
	}
	if !record.valid() {
		return windowRecord{}, ErrWindowRecord
	}
	return record, nil
}

func readControlJSON(root *os.Root, name string, dst any) (retErr error) {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if info.Mode() != 0o600 || info.Size() > 16<<10 {
		return ErrWindowRecord
	}
	f, err := root.Open(name)
	if err != nil {
		return ErrWindowRecord
	}
	defer func() { retErr = errors.Join(retErr, f.Close()) }()
	decoder := json.NewDecoder(io.LimitReader(f, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return ErrWindowRecord
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return ErrWindowRecord
	}
	return nil
}

func writeWindow(root *os.Root, record windowRecord) error {
	return writeRecord(root, recordName, record)
}

func writeRecord(root *os.Root, name string, record windowRecord) (retErr error) {
	return writeControlJSON(root, name, recordNext, record, func(_ string, action func() error) error { return action() })
}

func writeControlJSON(root *os.Root, name, next string, record any, step switchStep) (retErr error) {
	// 未改名的临时记录从未生效。它可在本锁内替换，旧记录始终可读。
	if err := root.Remove(next); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := root.OpenFile(next, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			if err := root.Remove(next); err != nil && !errors.Is(err, os.ErrNotExist) {
				retErr = errors.Join(retErr, err)
			}
		}
	}()
	err = json.NewEncoder(f).Encode(record)
	if err == nil {
		err = step("file_sync", f.Sync)
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := step("rename", func() error { return root.Rename(next, name) }); err != nil {
		return err
	}
	return step("directory_sync", func() error { return syncDirectory(root) })
}

// saveTerminalResult 在新窗口替换旧窗口前固定尚可查询的结果。归档中不保留
// 兑换能力或候选信息，即使新窗口写入中断，也能从当前记录正常查询。
func saveTerminalResult(root *os.Root, record windowRecord, now time.Time) error {
	if record.Closed.IsZero() {
		return nil
	}
	name := resultPrefix + record.ID + resultSuffix
	if record.Grant == "" || !now.Before(record.credentialUntil()) {
		// 上次开窗可能在保存结果后中断。替换当前记录前须清掉失效副本。
		if err := root.Remove(name); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		return syncDirectory(root)
	}
	record.Code, record.CodeUntil = "", time.Time{}
	record.Candidate = stagedAuthentication{}
	return writeRecord(root, name, record)
}

// scanTerminalResults 查找未到期的结果。定期清理时不传 match，并保留损坏的记录。
func scanTerminalResults(root *os.Root, now time.Time, match func(windowRecord) bool) (windowRecord, error) {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return windowRecord{}, err
	}
	var failures error
	for _, entry := range entries {
		name := entry.Name()
		id, prefixed := strings.CutPrefix(name, resultPrefix)
		id, suffixed := strings.CutSuffix(id, resultSuffix)
		if !prefixed || !suffixed || !validID(id) {
			continue
		}
		record, err := readRecord(root, name)
		if err != nil || record.ID != id || record.Closed.IsZero() || record.Grant == "" || record.Code != "" {
			failures = errors.Join(failures, ErrWindowRecord, err)
			continue
		}
		if !now.Before(record.credentialUntil()) {
			if match == nil {
				failures = errors.Join(failures, root.Remove(name))
			}
			continue
		}
		if match != nil && match(record) {
			return record, nil
		}
	}
	return windowRecord{}, failures
}

func syncDirectory(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
