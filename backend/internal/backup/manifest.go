package backup

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	archiveVersion = 1
	manifestName   = "manifest.json"
	maxManifest    = 16 << 20
)

type Envelope string

const (
	PlainGzip Envelope = "gzip"
	AgeV1     Envelope = "age-v1"
)

// Manifest 记录归档格式和文件摘要，数据库内容在后续预检独立核对。
type Manifest struct {
	FormatVersion int          `json:"format_version"`
	Envelope      Envelope     `json:"envelope"`
	SourceMode    string       `json:"source_mode"`
	AppVersion    string       `json:"app_version"`
	SchemaVersion int          `json:"schema_version"`
	SnapshotAt    time.Time    `json:"snapshot_at"`
	Files         []fileDigest `json:"files"`
}

func makeManifest(ctx context.Context, snap FixedSnapshot, sourceMode, appVersion string, envelope Envelope) (Manifest, error) {
	source := snap.work.root
	db, err := digestFile(ctx, source, "app.db", snap.DatabaseBytes)
	if err != nil {
		return Manifest{}, err
	}
	files, err := snap.files.digests(ctx, source)
	if err != nil {
		return Manifest{}, err
	}
	return Manifest{
		FormatVersion: archiveVersion, Envelope: envelope, SourceMode: sourceMode,
		AppVersion: appVersion, SchemaVersion: snap.SchemaVersion, SnapshotAt: snap.SnapshotAt.UTC(),
		Files: append([]fileDigest{db}, files...),
	}, nil
}

func (m Manifest) validate(envelope Envelope) (int64, error) {
	if m.FormatVersion > archiveVersion {
		return 0, ErrArchiveVersion
	}
	if m.FormatVersion != archiveVersion || m.Envelope != envelope ||
		(m.Envelope != PlainGzip && m.Envelope != AgeV1) ||
		m.SchemaVersion <= 0 || m.SnapshotAt.IsZero() || strings.TrimSpace(m.AppVersion) == "" ||
		len(m.AppVersion) > 128 || !utf8.ValidString(m.AppVersion) || strings.ContainsFunc(m.AppVersion, unicode.IsControl) {
		return 0, ErrArchiveInvalid
	}
	if m.SourceMode != "prod" {
		return 0, ErrMode
	}
	if len(m.Files) >= maxArchiveFiles {
		return 0, ErrArchiveLimit
	}
	if len(m.Files) == 0 || m.Files[0].Path != "app.db" || m.Files[0].Size <= 0 {
		return 0, ErrArchiveInvalid
	}
	if m.Files[0].Size > maxDatabaseBytes {
		return 0, ErrDatabaseLimit
	}
	var total int64
	for i, file := range m.Files {
		if !validPayloadPath(file.Path) || file.Size < 0 || !validSHA256(file.SHA256) ||
			(i > 0 && m.Files[i-1].Path >= file.Path) {
			return 0, ErrArchiveInvalid
		}
		if file.Size > maxExpandedBytes-total {
			return 0, ErrExpandedLimit
		}
		total += file.Size
		for parent := path.Dir(file.Path); parent != "."; parent = path.Dir(parent) {
			if _, declared := slices.BinarySearchFunc(m.Files[:i], parent, func(f fileDigest, name string) int {
				return strings.Compare(f.Path, name)
			}); declared {
				return 0, ErrArchiveInvalid
			}
		}
	}
	return total, nil
}

func validPayloadPath(name string) bool {
	return validArchivePath(name) && (name == "app.db" || strings.HasPrefix(name, "contents/") ||
		strings.HasPrefix(name, "public/site/") || strings.HasPrefix(name, "public/installers/"))
}

func validSHA256(s string) bool {
	return len(s) == 64 && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f')
	})
}

func decodeManifest(raw []byte) (Manifest, error) {
	var m Manifest
	var stamp string
	if !utf8.Valid(raw) {
		return m, ErrArchiveInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	err := decodeObject(dec, map[string]any{
		"format_version": &m.FormatVersion, "envelope": &m.Envelope, "source_mode": &m.SourceMode,
		"app_version": &m.AppVersion, "schema_version": &m.SchemaVersion, "snapshot_at": &stamp,
		"files": func() error { return m.decodeFiles(dec) },
	})
	if err != nil {
		return m, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return m, ErrArchiveInvalid
	}
	m.SnapshotAt, err = time.Parse(time.RFC3339Nano, stamp)
	if err != nil || stamp != m.SnapshotAt.UTC().Format(time.RFC3339Nano) {
		return m, ErrArchiveInvalid
	}
	return m, nil
}

func (m *Manifest) decodeFiles(dec *json.Decoder) error {
	if err := jsonDelimiter(dec, '['); err != nil {
		return err
	}
	for dec.More() {
		if len(m.Files) >= maxArchiveFiles-1 {
			return ErrArchiveLimit
		}
		var entry fileDigest
		if err := decodeObject(dec, map[string]any{"path": &entry.Path, "size": &entry.Size, "sha256": &entry.SHA256}); err != nil {
			return err
		}
		m.Files = append(m.Files, entry)
	}
	return jsonDelimiter(dec, ']')
}

// decodeObject 按精确字段名逐项消费，拒绝重复、缺项、未知键和 null。
func decodeObject(dec *json.Decoder, fields map[string]any) error {
	if err := jsonDelimiter(dec, '{'); err != nil {
		return err
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return ErrArchiveInvalid
		}
		name, ok := key.(string)
		dest, known := fields[name]
		if !ok || !known {
			return ErrArchiveInvalid
		}
		delete(fields, name)
		if read, ok := dest.(func() error); ok {
			if err := read(); err != nil {
				return err
			}
			continue
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil || bytes.Equal(value, []byte("null")) || json.Unmarshal(value, dest) != nil {
			return ErrArchiveInvalid
		}
	}
	if len(fields) != 0 {
		return ErrArchiveInvalid
	}
	return jsonDelimiter(dec, '}')
}

func jsonDelimiter(dec *json.Decoder, want json.Delim) error {
	token, err := dec.Token()
	if err != nil || token != want {
		return ErrArchiveInvalid
	}
	return nil
}

func verifyDigest(sum []byte, file fileDigest) error {
	if hex.EncodeToString(sum) != file.SHA256 {
		return errors.New("固定或候选文件摘要与清单不一致")
	}
	return nil
}
