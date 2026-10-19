package modelpack

import (
	"encoding/binary"
	"fmt"
	"io"
)

// zipDirEntry is one entry of an OA model archive as the in-house reader
// found it: its name, CRC-32 and size (STORED, so packed and decoded sizes
// are one), where its local header starts and where its data starts.
type zipDirEntry struct {
	name   string
	crc    uint32
	size   int64
	header int64
	data   int64
}

// The archive's zip subset (INF-MP6) as the reader accepts it.
const (
	zipLocalSig    = 0x04034b50
	zipCentralSig  = 0x02014b50
	zipEOCDSig     = 0x06054b50
	zip64EOCDSig   = 0x06064b50
	zip64LocSig    = 0x07064b50
	zipZip64Record = zip64EOCDLen - 12
	// zipMaxGap is the most zero bytes the writer puts before a local
	// header: the padding excess, at most the zipalign field's fixed bytes
	// and a local Zip64 field (zipWriter.begin).
	zipMaxGap = 26
	// maxDirectoryBytes bounds the central directory a reader loads.
	maxDirectoryBytes = 64 << 20
)

// readZipDirectory reads the zip layer of an OA model archive of size bytes
// from r with OA's own reader (INF-MP6). It accepts the subset the
// archive's writer writes and refuses everything else (ErrCorrupt):
//
//   - an end record that is not the file's last 22 bytes, carries a
//     comment, or names another disk;
//   - a Zip64 end record or locator that is missing where a field holds its
//     Zip64 marker, sits elsewhere than just before the end record, or
//     disagrees with the end record;
//   - a central directory that does not end where the end records start,
//     holds another number of entries, or exceeds 64 MiB;
//   - an entry with a compression method other than STORED, two sizes, a
//     flag other than UTF-8 (encryption, a data descriptor, a masked
//     header), another disk, an extra field that overruns its entry or
//     repeats an ID, or a Zip64 field present without its marker or missing
//     beside one;
//   - a local header that disagrees with its central entry in name, flags,
//     method, CRC-32 or sizes;
//   - entries that overlap, appear out of order, leave more than 26 bytes
//     or a non-zero byte between them, or leave any byte before the central
//     directory;
//   - a first entry that is not the index at the archive's first byte.
//
// It reads no entry's data.
func readZipDirectory(r io.ReaderAt, size int64) ([]zipDirEntry, error) {
	bad := func(format string, args ...any) ([]zipDirEntry, error) {
		return nil, fmt.Errorf("%w: zip: %s", ErrCorrupt, fmt.Sprintf(format, args...))
	}
	if size < zipEOCDLen {
		return bad("%d bytes hold no end record", size)
	}
	eocdAt := size - zipEOCDLen
	eocd := make([]byte, zipEOCDLen)
	if err := readFull(r, eocd, eocdAt); err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	if le.Uint32(eocd) != zipEOCDSig {
		return bad("no end record in the last %d bytes", zipEOCDLen)
	}
	disk, cdDisk := le.Uint16(eocd[4:]), le.Uint16(eocd[6:])
	onDisk16, count16 := le.Uint16(eocd[8:]), le.Uint16(eocd[10:])
	cdSize32, cdStart32 := le.Uint32(eocd[12:]), le.Uint32(eocd[16:])
	if comment := le.Uint16(eocd[20:]); comment != 0 {
		return bad("an archive comment of %d bytes", comment)
	}
	if disk != 0 || cdDisk != 0 || onDisk16 != count16 {
		return bad("a multi-disk end record")
	}
	count, cdSize, cdStart := uint64(count16), uint64(cdSize32), uint64(cdStart32)
	cdEnd := eocdAt
	if count16 == zip16Max || cdSize32 == zip32Max || cdStart32 == zip32Max {
		locAt := eocdAt - zip64LocatorLn
		recAt := locAt - zip64EOCDLen
		if recAt < 0 {
			return bad("a Zip64 marker and no room for its records")
		}
		rec := make([]byte, zip64EOCDLen+zip64LocatorLn)
		if err := readFull(r, rec, recAt); err != nil {
			return nil, err
		}
		loc := rec[zip64EOCDLen:]
		if le.Uint32(loc) != zip64LocSig || le.Uint32(loc[4:]) != 0 || le.Uint64(loc[8:]) != uint64(recAt) || le.Uint32(loc[16:]) != 1 {
			return bad("a Zip64 marker and no Zip64 locator just before the end record")
		}
		if le.Uint32(rec) != zip64EOCDSig || le.Uint64(rec[4:]) != zipZip64Record ||
			le.Uint32(rec[16:]) != 0 || le.Uint32(rec[20:]) != 0 || le.Uint64(rec[24:]) != le.Uint64(rec[32:]) {
			return bad("a Zip64 end record that is malformed or names another disk")
		}
		c64, s64, o64 := le.Uint64(rec[32:]), le.Uint64(rec[40:]), le.Uint64(rec[48:])
		if (count16 != zip16Max && uint64(count16) != c64) || (cdSize32 != zip32Max && uint64(cdSize32) != s64) ||
			(cdStart32 != zip32Max && uint64(cdStart32) != o64) {
			return bad("the Zip64 end record disagrees with the end record")
		}
		count, cdSize, cdStart = c64, s64, o64
		cdEnd = recAt
	}
	if cdStart > uint64(cdEnd) || cdSize != uint64(cdEnd)-cdStart {
		return bad("the central directory [%d, +%d) does not end where the end records start, at %d", cdStart, cdSize, cdEnd)
	}
	if cdSize > maxDirectoryBytes {
		return bad("a central directory of %d bytes", cdSize)
	}
	if count == 0 || count > cdSize/zipCentralLen {
		return bad("%d entries in a central directory of %d bytes", count, cdSize)
	}
	cd := make([]byte, cdSize)
	if err := readFull(r, cd, int64(cdStart)); err != nil {
		return nil, err
	}
	entries := make([]zipDirEntry, 0, count)
	at := 0
	for i := uint64(0); i < count; i++ {
		if len(cd)-at < zipCentralLen || le.Uint32(cd[at:]) != zipCentralSig {
			return bad("central entry %d is not a central header", i)
		}
		h := cd[at : at+zipCentralLen]
		flags, method := le.Uint16(h[8:]), le.Uint16(h[10:])
		crc := le.Uint32(h[16:])
		csize32, usize32 := le.Uint32(h[20:]), le.Uint32(h[24:])
		nameLen, extraLen, commentLen := int(le.Uint16(h[28:])), int(le.Uint16(h[30:])), int(le.Uint16(h[32:]))
		disk16 := le.Uint16(h[34:])
		off32 := le.Uint32(h[42:])
		at += zipCentralLen
		if len(cd)-at < nameLen+extraLen+commentLen {
			return bad("central entry %d runs past the central directory", i)
		}
		name := string(cd[at : at+nameLen])
		extra := cd[at+nameLen : at+nameLen+extraLen]
		at += nameLen + extraLen + commentLen
		if nameLen == 0 {
			return bad("central entry %d has no name", i)
		}
		if flags&^zipFlagUTF8 != 0 {
			return bad("%s carries flags %#04x: encryption, a data descriptor or another feature", name, flags)
		}
		if method != 0 {
			return bad("%s uses compression method %d, not STORED", name, method)
		}
		fields, err := extraFields(extra)
		if err != nil {
			return bad("%s: central %v", name, err)
		}
		usize, csize, off, d := uint64(usize32), uint64(csize32), uint64(off32), uint32(disk16)
		z64, has := fields[zipZip64ID]
		if has != (usize32 == zip32Max || csize32 == zip32Max || off32 == zip32Max || disk16 == zip16Max) {
			return bad("%s: a Zip64 field without its marker, or a marker without its field", name)
		}
		if has {
			take := func(marked bool, wide int) (uint64, bool) {
				if !marked {
					return 0, true
				}
				if len(z64) < wide {
					return 0, false
				}
				var v uint64
				if wide == 8 {
					v = le.Uint64(z64)
				} else {
					v = uint64(le.Uint32(z64))
				}
				z64 = z64[wide:]
				return v, true
			}
			var ok [4]bool
			var v [4]uint64
			v[0], ok[0] = take(usize32 == zip32Max, 8)
			v[1], ok[1] = take(csize32 == zip32Max, 8)
			v[2], ok[2] = take(off32 == zip32Max, 8)
			v[3], ok[3] = take(disk16 == zip16Max, 4)
			if !ok[0] || !ok[1] || !ok[2] || !ok[3] || len(z64) != 0 {
				return bad("%s: a central Zip64 field of the wrong length", name)
			}
			if usize32 == zip32Max {
				usize = v[0]
			}
			if csize32 == zip32Max {
				csize = v[1]
			}
			if off32 == zip32Max {
				off = v[2]
			}
			if disk16 == zip16Max {
				d = uint32(v[3])
			}
		}
		if d != 0 {
			return bad("%s starts on disk %d", name, d)
		}
		if csize != usize {
			return bad("%s holds %d bytes for %d: a STORED entry has one size", name, csize, usize)
		}
		if usize > uint64(cdStart) || off > uint64(cdStart) {
			return bad("%s of %d bytes at %d lies past the central directory", name, usize, off)
		}
		e, err := readLocal(r, name, flags, crc, int64(usize), int64(off), usize32 == zip32Max, int64(cdStart))
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	if at != len(cd) {
		return bad("%d bytes after the last central entry", len(cd)-at)
	}
	if entries[0].name != archiveIndexEntry || entries[0].header != 0 {
		return bad("the first entry is %q at %d, not the index at 0", entries[0].name, entries[0].header)
	}
	gap := make([]byte, zipMaxGap)
	for i := 1; i <= len(entries); i++ {
		end, next := entries[i-1].data+entries[i-1].size, int64(cdStart)
		if i < len(entries) {
			next = entries[i].header
		}
		if next < end || next-end > zipMaxGap || (i == len(entries) && next != end) {
			return bad("%s ends at %d and the next record starts at %d: entries overlap, are out of order or leave a gap", entries[i-1].name, end, next)
		}
		g := gap[:next-end]
		if err := readFull(r, g, end); err != nil {
			return nil, err
		}
		for _, b := range g {
			if b != 0 {
				return bad("a non-zero byte between entries at %d", end)
			}
		}
	}
	return entries, nil
}

// readLocal reads and checks the local header of the central entry name at
// off, whose data must end at or before limit.
func readLocal(r io.ReaderAt, name string, flags uint16, crc uint32, size, off int64, zip64Sizes bool, limit int64) (zipDirEntry, error) {
	bad := func(format string, args ...any) (zipDirEntry, error) {
		return zipDirEntry{}, fmt.Errorf("%w: zip: %s: %s", ErrCorrupt, name, fmt.Sprintf(format, args...))
	}
	le := binary.LittleEndian
	if limit-off < zipLocalLen {
		return bad("no room for a local header at %d", off)
	}
	h := make([]byte, zipLocalLen)
	if err := readFull(r, h, off); err != nil {
		return zipDirEntry{}, err
	}
	nameLen, extraLen := int64(le.Uint16(h[26:])), int64(le.Uint16(h[28:]))
	if le.Uint32(h) != zipLocalSig || le.Uint16(h[6:]) != flags || le.Uint16(h[8:]) != 0 || le.Uint32(h[14:]) != crc ||
		nameLen != int64(len(name)) {
		return bad("the local header at %d disagrees with the central directory", off)
	}
	if limit-off-zipLocalLen < nameLen+extraLen {
		return bad("the local header at %d runs past the central directory", off)
	}
	tail := make([]byte, nameLen+extraLen)
	if err := readFull(r, tail, off+zipLocalLen); err != nil {
		return zipDirEntry{}, err
	}
	if string(tail[:nameLen]) != name {
		return bad("the local header at %d names %q", off, tail[:nameLen])
	}
	fields, err := extraFields(tail[nameLen:])
	if err != nil {
		return bad("local %v", err)
	}
	csize32, usize32 := le.Uint32(h[18:]), le.Uint32(h[22:])
	z64, has := fields[zipZip64ID]
	switch {
	case zip64Sizes:
		if csize32 != zip32Max || usize32 != zip32Max || !has || len(z64) != 16 ||
			le.Uint64(z64) != uint64(size) || le.Uint64(z64[8:]) != uint64(size) {
			return bad("the local Zip64 sizes disagree with the central directory")
		}
	case has || int64(csize32) != size || int64(usize32) != size:
		return bad("the local sizes disagree with the central directory")
	}
	data := off + zipLocalLen + nameLen + extraLen
	if size > limit-data {
		return bad("%d bytes at %d reach past the central directory at %d", size, data, limit)
	}
	return zipDirEntry{name: name, crc: crc, size: size, header: off, data: data}, nil
}

// extraFields splits a zip extra field into its records by ID, refusing a
// record that overruns the field and an ID that repeats.
func extraFields(b []byte) (map[uint16][]byte, error) {
	out := map[uint16][]byte{}
	for len(b) > 0 {
		if len(b) < 4 {
			return nil, fmt.Errorf("extra field of %d trailing bytes", len(b))
		}
		id, n := binary.LittleEndian.Uint16(b), int(binary.LittleEndian.Uint16(b[2:]))
		if len(b)-4 < n {
			return nil, fmt.Errorf("extra field %#04x of %d bytes overruns its entry", id, n)
		}
		if _, dup := out[id]; dup {
			return nil, fmt.Errorf("extra field %#04x twice", id)
		}
		out[id] = b[4 : 4+n]
		b = b[4+n:]
	}
	return out, nil
}

// readFull reads len(b) bytes at off, a short read being ErrCorrupt.
func readFull(r io.ReaderAt, b []byte, off int64) error {
	n, err := r.ReadAt(b, off)
	if n == len(b) {
		return nil
	}
	if err == nil || err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("%w: zip: %d bytes at %d: %w", ErrCorrupt, len(b), off, err)
}
