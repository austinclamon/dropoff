package main

import (
	"encoding/binary"
	"errors"
	"os"
)

// An upload's file list lives in .upload.idx, laid out so the server can read
// one file's entry without reading the others:
//
//	"DROPIDX1"            8 bytes
//	count                 8 bytes
//	count offsets         8 bytes each: where each file's record starts
//	records               size (8 bytes), name length (2 bytes), name
//
// Finding file n is two small reads, however many files the upload has. The
// file is written once when the upload starts and never changed. Every number
// read back is checked, so a damaged file fails safely.

const (
	indexFile   = ".upload.idx"
	indexMagic  = "DROPIDX1"
	indexHead   = 16
	recordHead  = 10
	maxFileSize = 1 << 60
)

var errBadIndex = errors.New("upload list is damaged")

// writeIndex writes the list atomically: a temp file first, then a rename.
func writeIndex(file string, files []sessionEntry) error {
	tableEnd := indexHead + 8*len(files)
	size := tableEnd
	for _, f := range files {
		size += recordHead + len(f.Path)
	}
	b := make([]byte, tableEnd, size)
	copy(b, indexMagic)
	binary.LittleEndian.PutUint64(b[8:], uint64(len(files)))
	for i, f := range files {
		binary.LittleEndian.PutUint64(b[indexHead+8*i:], uint64(len(b)))
		b = binary.LittleEndian.AppendUint64(b, uint64(f.Size))
		b = binary.LittleEndian.AppendUint16(b, uint16(len(f.Path)))
		b = append(b, f.Path...)
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

type uploadIndex struct {
	f     *os.File
	size  int64
	count int
}

func openIndex(file string) (*uploadIndex, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	x := &uploadIndex{f: f}
	info, err := f.Stat()
	var head [indexHead]byte
	if err == nil {
		_, err = f.ReadAt(head[:], 0)
	}
	if err != nil {
		f.Close()
		return nil, errBadIndex
	}
	x.size = info.Size()
	count := binary.LittleEndian.Uint64(head[8:])
	if string(head[:8]) != indexMagic || count > uint64(x.size-indexHead)/8 {
		f.Close()
		return nil, errBadIndex
	}
	x.count = int(count)
	return x, nil
}

func (x *uploadIndex) Close() error { return x.f.Close() }

// Entry reads file n's path and size.
func (x *uploadIndex) Entry(n int) (sessionEntry, error) {
	if n < 0 || n >= x.count {
		return sessionEntry{}, errNotFound
	}
	var slot [8]byte
	if _, err := x.f.ReadAt(slot[:], int64(indexHead+8*n)); err != nil {
		return sessionEntry{}, errBadIndex
	}
	off := binary.LittleEndian.Uint64(slot[:])
	if off < uint64(indexHead+8*x.count) || off > uint64(x.size-recordHead) {
		return sessionEntry{}, errBadIndex
	}
	var rec [recordHead]byte
	if _, err := x.f.ReadAt(rec[:], int64(off)); err != nil {
		return sessionEntry{}, errBadIndex
	}
	size := binary.LittleEndian.Uint64(rec[:8])
	nameLen := int64(binary.LittleEndian.Uint16(rec[8:]))
	if size > maxFileSize || nameLen == 0 || nameLen > maxPathBytes || int64(off)+recordHead+nameLen > x.size {
		return sessionEntry{}, errBadIndex
	}
	name := make([]byte, nameLen)
	if _, err := x.f.ReadAt(name, int64(off)+recordHead); err != nil {
		return sessionEntry{}, errBadIndex
	}
	e := sessionEntry{Path: string(name), Size: int64(size)}
	if !storedPathOK(e.Path) {
		return sessionEntry{}, errBadIndex
	}
	return e, nil
}

// readIndex reads the whole list, for finishing an upload.
func readIndex(file string) ([]sessionEntry, error) {
	x, err := openIndex(file)
	if err != nil {
		return nil, err
	}
	defer x.Close()
	out := make([]sessionEntry, x.count)
	for i := range out {
		if out[i], err = x.Entry(i); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// storedPathOK reports whether p is a path the server itself would have made:
// already clean, and not one of Dropoff's own file names.
func storedPathOK(p string) bool {
	return p != "" && len(p) <= maxPathBytes && CleanPath(p) == p && !reservedTop(p)
}
