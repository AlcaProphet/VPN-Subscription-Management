package backup

import (
	"archive/tar"
	"bytes"
	"io"
	"strconv"
)

const (
	tarBlock           = 512
	maxTarHeaders      = 2 * maxArchiveFiles
	maxPAXEntry        = 64 << 10
	maxPAXBytes        = 8 << 20
	maxArchiveOverhead = 128 << 20
)

type tarBudget struct {
	logical, headers int
	pax, overhead    int64
}

func (b *tarBudget) add(size, pax int64, manifest bool) error {
	b.logical++
	b.headers++
	b.overhead += tarBlock + tarPadding(size)
	if manifest {
		b.overhead += size
	}
	if pax != 0 {
		b.headers++
		b.pax += pax
		b.overhead += tarBlock + pax + tarPadding(pax)
	}
	if b.logical > maxArchiveFiles || b.headers > maxTarHeaders || pax > maxPAXEntry || b.pax > maxPAXBytes ||
		b.overhead+2*tarBlock > maxArchiveOverhead {
		return ErrArchiveLimit
	}
	return nil
}

func tarPadding(size int64) int64 { return -size & (tarBlock - 1) }

func archiveTarHeader(name string, size int64) *tar.Header {
	return &tar.Header{Name: name, Size: size, Mode: 0o600, Typeflag: tar.TypeReg, Format: tar.FormatUSTAR | tar.FormatPAX}
}

// checkTarBudget 以实际写出器生成的头预检导出大小，PAX 开销与读取规则一致。
func checkTarBudget(manifestSize int, files []fileDigest) error {
	var budget tarBudget
	if err := budget.add(int64(manifestSize), 0, true); err != nil {
		return err
	}
	var header bytes.Buffer
	for _, file := range files {
		header.Reset()
		if err := tar.NewWriter(&header).WriteHeader(archiveTarHeader(file.Path, file.Size)); err != nil {
			return err
		}
		var pax int64
		if header.Len() != tarBlock {
			var err error
			pax, err = tarSize(header.Bytes()[:tarBlock])
			if err != nil {
				return err
			}
		}
		if err := budget.add(file.Size, pax, false); err != nil {
			return err
		}
	}
	return nil
}

type strictTar struct {
	r io.Reader
	tarBudget
}

// header 显式读取物理边界与扩展记录，再用标准库核验 tar 头校验和及解释有效路径。
func (t *strictTar) header(manifest bool) (*tar.Header, error) {
	var first, actual [tarBlock]byte
	if _, err := io.ReadFull(t.r, first[:]); err != nil {
		return nil, err
	}
	block := first[:]
	var extension []byte
	var pax int64
	if first[156] == tar.TypeXHeader {
		var err error
		pax, err = tarSize(block)
		if err != nil || pax == 0 || manifest || !ustar(block) {
			return nil, ErrArchiveInvalid
		}
		if pax > maxPAXEntry || pax+t.pax > maxPAXBytes {
			return nil, ErrArchiveLimit
		}
		extension = make([]byte, pax+tarPadding(pax))
		if _, err := io.ReadFull(t.r, extension); err != nil {
			return nil, err
		}
		if !paxPath(extension[:pax]) || !zeroed(extension[pax:]) {
			return nil, ErrArchiveInvalid
		}
		if _, err := io.ReadFull(t.r, actual[:]); err != nil {
			return nil, err
		}
		block = actual[:]
	}
	if block[156] != tar.TypeReg || !ustar(block) {
		return nil, ErrArchiveInvalid
	}
	source := io.Reader(bytes.NewReader(block))
	if pax != 0 {
		source = io.MultiReader(bytes.NewReader(first[:]), bytes.NewReader(extension), source)
	}
	h, err := tar.NewReader(source).Next()
	if err != nil {
		return nil, ErrArchiveInvalid
	}
	size, err := tarSize(block)
	if err != nil || h.Size != size || h.Linkname != "" {
		return nil, ErrArchiveInvalid
	}
	if manifest && h.Name != manifestName {
		if h.Name == "app.db" {
			return nil, ErrArchiveLegacy
		}
		return nil, ErrArchiveInvalid
	}
	if manifest && size > maxManifest {
		return nil, ErrArchiveLimit
	}
	return h, t.add(size, pax, manifest)
}

func (t *strictTar) padding(size int64) error {
	var padding [tarBlock]byte
	return readZeros(t.r, padding[:tarPadding(size)])
}

func (t *strictTar) finish() error {
	var end [2 * tarBlock]byte
	return readZeros(t.r, end[:])
}

func tarSize(block []byte) (int64, error) {
	n, err := strconv.ParseUint(string(bytes.Trim(block[124:136], " \x00")), 8, 63)
	if err != nil {
		return 0, ErrArchiveInvalid
	}
	return int64(n), nil
}

func ustar(block []byte) bool {
	return string(block[257:265]) == "ustar\x0000"
}

func paxPath(data []byte) bool {
	length, value, ok := bytes.Cut(data, []byte(" "))
	return ok && string(length) == strconv.Itoa(len(data)) && bytes.HasPrefix(value, []byte("path=")) &&
		value[len(value)-1] == '\n' && validPayloadPath(string(value[len("path="):len(value)-1]))
}

func readZeros(r io.Reader, block []byte) error {
	if _, err := io.ReadFull(r, block); err != nil {
		return err
	}
	if !zeroed(block) {
		return ErrArchiveInvalid
	}
	return nil
}

func zeroed(block []byte) bool {
	for _, b := range block {
		if b != 0 {
			return false
		}
	}
	return true
}
