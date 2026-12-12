package main

import (
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"compress/flate"
	"compress/zlib"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path"
	"slices"
	"strings"
)

type iopEntry struct {
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	Compressed int64  `json:"compressedSize"`
	CRC        uint32 `json:"crc32"`
	Method     uint16 `json:"compressionMethod"`
	Encrypted  bool   `json:"encrypted"`
}

type zipCrypto struct {
	source io.Reader
	keys   [3]uint32
}

func newZipCrypto(source io.Reader, password string) *zipCrypto {
	reader := &zipCrypto{source: source, keys: [3]uint32{0x12345678, 0x23456789, 0x34567890}}
	for _, b := range []byte(password) {
		reader.update(b)
	}
	return reader
}

func (r *zipCrypto) update(b byte) {
	r.keys[0] = crc32.IEEETable[byte(r.keys[0])^b] ^ r.keys[0]>>8
	r.keys[1] = (r.keys[1]+r.keys[0]&255)*134775813 + 1
	r.keys[2] = crc32.IEEETable[byte(r.keys[2])^byte(r.keys[1]>>24)] ^ r.keys[2]>>8
}

func (r *zipCrypto) Read(p []byte) (int, error) {
	n, err := r.source.Read(p)
	for i := range p[:n] {
		t := (r.keys[2] & 0xffff) | 2
		p[i] ^= byte(t * (t ^ 1) >> 8)
		r.update(p[i])
	}
	return n, err
}

func decodeIOP(ctx context.Context, input *os.File, expected string, passwords []string, output *os.File, maxExpanded int64) (iopEntry, error) {
	var entry iopEntry
	info, err := input.Stat()
	if err != nil {
		return entry, err
	}
	size := info.Size()
	// A few legacy packages have a prefix before the first local ZIP header.
	prefix := make([]byte, min(size, 64<<10))
	if _, err := input.ReadAt(prefix, 0); err != nil {
		return entry, err
	}
	start := bytes.Index(prefix, []byte("PK\x03\x04"))
	if start < 0 || int64(start)+30 > size {
		return entry, fmt.Errorf("missing IOP local header")
	}
	header := make([]byte, 30)
	if _, err := input.ReadAt(header, int64(start)); err != nil {
		return entry, err
	}
	le := binary.LittleEndian
	flags, modTime := le.Uint16(header[6:]), le.Uint16(header[10:])
	entry.Method = le.Uint16(header[8:])
	entry.CRC = le.Uint32(header[14:])
	entry.Compressed = int64(le.Uint32(header[18:]))
	entry.Size = int64(le.Uint32(header[22:]))
	declared, extra := int(le.Uint16(header[26:])), int(le.Uint16(header[28:]))
	nameStart := int64(start) + 30
	name := make([]byte, min(int64(declared), size-nameStart))
	if _, err := input.ReadAt(name, nameStart); err != nil {
		return entry, err
	}
	actual := len(name)
	for i, b := range name {
		if b < 32 || b > 126 || bytes.HasPrefix(name[i:], []byte("PK")) {
			actual = i
			break
		}
	}
	entry.Name = string(name[:actual])

	// ZIP metadata can still be readable when the local filename length is wrong.
	var centralName string
	var centralOffset int64
	var legacyOffsets []int64
	if archive, zipErr := zip.NewReader(input, size); (zipErr == nil || zipErr == zip.ErrInsecurePath) && len(archive.File) > 0 {
		if len(archive.File) != 1 {
			return entry, fmt.Errorf("expected a single-entry IOP archive")
		}
		file := archive.File[0]
		if file.CompressedSize64 > uint64(size) || file.UncompressedSize64 > uint64(maxExpanded) {
			return entry, fmt.Errorf("IOP size exceeds input or extraction limit")
		}
		entry.CRC, entry.Method = file.CRC32, file.Method
		entry.Size, entry.Compressed = int64(file.UncompressedSize64), int64(file.CompressedSize64)
		flags |= file.Flags
		modTime = file.ModifiedTime
		centralName = file.Name
		centralOffset, _ = file.DataOffset()
	} else if directory, offset, ok := legacyIOPDirectory(input, size); ok {
		flags |= le.Uint16(directory[8:])
		entry.Method = le.Uint16(directory[10:])
		modTime = le.Uint16(directory[12:])
		entry.CRC = le.Uint32(directory[16:])
		entry.Compressed = int64(le.Uint32(directory[20:]))
		entry.Size = int64(le.Uint32(directory[24:]))
		payloadEnd := offset
		legacyOffsets = append(legacyOffsets, payloadEnd-entry.Compressed)
		if flags&8 != 0 {
			legacyOffsets = append(legacyOffsets, payloadEnd-entry.Compressed-16, payloadEnd-entry.Compressed-12)
		}
	}
	entry.Encrypted = flags&1 != 0
	if entry.Size > maxExpanded {
		return entry, fmt.Errorf("IOP expanded size %d exceeds limit %d", entry.Size, maxExpanded)
	}
	if entry.Encrypted && len(passwords) == 0 {
		return entry, fmt.Errorf("encrypted IOP requires a password")
	}
	offsets := make([]int64, 0, 12)
	addOffset := func(offset int64) {
		if offset >= nameStart && offset <= size-entry.Compressed && !slices.Contains(offsets, offset) {
			offsets = append(offsets, offset)
		}
	}
	expected = path.Base(strings.ReplaceAll(expected, "\\", "/"))
	if strings.HasSuffix(strings.ToLower(expected), ".iop") {
		expected = expected[:len(expected)-4]
	}
	addOffset(centralOffset)
	for _, length := range []int{declared, actual, len(expected), len(centralName), 16, 20, 22, 24, 26} {
		addOffset(nameStart + int64(length+extra))
		addOffset(nameStart + int64(length))
	}
	for _, offset := range legacyOffsets {
		addOffset(offset)
	}
	if !entry.Encrypted {
		passwords = []string{""}
	}
	for _, offset := range offsets {
		for _, password := range passwords {
			for _, wrapped := range []bool{false, true} {
				if wrapped && entry.Method != zip.Deflate {
					break
				}
				if err := ctx.Err(); err != nil {
					return entry, err
				}
				section := io.NewSectionReader(input, offset, entry.Compressed)
				var data io.Reader = section
				if entry.Encrypted {
					crypt := newZipCrypto(section, password)
					var check [12]byte
					if _, err := io.ReadFull(crypt, check[:]); err != nil ||
						(check[11] != byte(entry.CRC>>24) && check[11] != byte(modTime>>8)) {
						continue
					}
					data = crypt
				}
				if err := output.Truncate(0); err != nil {
					return entry, err
				}
				if _, err := output.Seek(0, io.SeekStart); err != nil {
					return entry, err
				}
				if err := writeIOPPayload(ctx, data, output, entry, wrapped); err != nil {
					continue
				}
				if expected != "." && expected != "" && (offset-nameStart == int64(len(expected)) ||
					offset-nameStart == int64(len(expected)+extra)) &&
					strings.EqualFold(string(name[:min(len(name), len(expected))]), expected[:min(len(name), len(expected))]) {
					entry.Name = expected
				} else if len(centralName) == declared && safePath(centralName) {
					entry.Name = centralName
				}
				if !safePath(entry.Name) {
					return entry, fmt.Errorf("unsafe IOP entry %q", entry.Name)
				}
				return entry, nil
			}
		}
	}
	return entry, fmt.Errorf("unable to decode IOP payload or verify CRC32 (method %d)", entry.Method)
}

// Some single-entry IOPs have a valid end record but incorrect lengths in
// the central directory entry. Its fixed-size fields still describe the data.
func legacyIOPDirectory(input io.ReaderAt, size int64) ([]byte, int64, bool) {
	const endSize = 22
	const fixedEntrySize = 46
	tail := make([]byte, min(size, endSize+65535))
	tailOffset := size - int64(len(tail))
	if _, err := input.ReadAt(tail, tailOffset); err != nil {
		return nil, 0, false
	}
	le := binary.LittleEndian
	signature := []byte("PK\x05\x06")
	for i := len(tail) - endSize; i >= 0; i-- {
		end := tail[i:]
		if !bytes.HasPrefix(end, signature) || int(le.Uint16(end[20:])) != len(end)-endSize ||
			le.Uint32(end[4:]) != 0 || le.Uint16(end[8:]) != 1 || le.Uint16(end[10:]) != 1 {
			continue
		}
		dirSize := int64(le.Uint32(end[12:]))
		offset := tailOffset + int64(i) - dirSize
		if dirSize < fixedEntrySize || offset < int64(le.Uint32(end[16:])) {
			continue
		}
		header := make([]byte, fixedEntrySize)
		if _, err := input.ReadAt(header, offset); err == nil && bytes.HasPrefix(header, []byte("PK\x01\x02")) {
			return header, offset, true
		}
	}
	return nil, 0, false
}

func writeIOPPayload(ctx context.Context, input io.Reader, output io.Writer, entry iopEntry, wrapped bool) error {
	var body io.Reader = input
	switch entry.Method {
	case zip.Store:
	case zip.Deflate:
		if wrapped {
			reader, err := zlib.NewReader(input)
			if err != nil {
				return err
			}
			defer reader.Close()
			body = reader
		} else {
			reader := flate.NewReader(input)
			defer reader.Close()
			body = reader
		}
	case 12:
		body = bzip2.NewReader(input)
	default:
		return fmt.Errorf("unsupported compression method %d", entry.Method)
	}
	check := crc32.NewIEEE()
	count, err := io.Copy(io.MultiWriter(output, check), io.LimitReader(contextReader{ctx, body}, entry.Size+1))
	if err != nil {
		return err
	}
	if count != entry.Size || check.Sum32() != entry.CRC {
		return fmt.Errorf("IOP size or CRC32 mismatch")
	}
	return nil
}

var iniXORTable = [30]byte{
	0x00, 0x2d, 0x50, 0x31, 0x39, 0x00, 0x09, 0xe5, 0x82, 0x4b,
	0x73, 0x6a, 0x32, 0x34, 0xce, 0xcf, 0x36, 0x38, 0x39, 0x27,
	0x6a, 0x1c, 0xe6, 0xf7, 0x5c, 0x47, 0x33, 0x32, 0x32, 0x30,
}

func isINIPath(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".ini")
}

func iniControlByteCount(data []byte) int {
	count := 0
	for _, b := range data {
		if (b < 0x20 && b != '\t' && b != '\n' && b != '\r') || b == 0x7f {
			count++
		}
	}
	return count
}

// decodeINIBytes reverses Lost Saga's symmetric 30-byte XOR scrambling on encrypted INI payloads.
// Plain-text INI files are returned unchanged.
func decodeINIBytes(data []byte) ([]byte, bool) {
	n := len(data)
	rawCtrl := iniControlByteCount(data)
	if n == 0 || rawCtrl == 0 {
		return data, false
	}
	decoded := make([]byte, n)
	for i, b := range data {
		decoded[i] = b ^ iniXORTable[i%len(iniXORTable)] ^ iniXORTable[(n-i)%len(iniXORTable)]
	}
	decCtrl := iniControlByteCount(decoded)
	if decCtrl == 0 || (iniControlByteCount(decoded[:min(256, n)]) == 0 && decCtrl < rawCtrl) {
		return decoded, true
	}
	return data, false
}

func decodeINIFile(file *os.File, size int64) error {
	const maxINIBytes = 64 << 20
	if size <= 0 || size > maxINIBytes {
		return nil
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(file, maxINIBytes+1))
	if err != nil {
		return err
	}
	decoded, ok := decodeINIBytes(data)
	if !ok {
		return nil
	}
	if err := file.Truncate(0); err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err = file.Write(decoded)
	return err
}
