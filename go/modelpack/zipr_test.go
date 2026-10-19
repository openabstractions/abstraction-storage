package modelpack

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var le = binary.LittleEndian

// archiveBytes is a valid OA model archive of archiveSources, with Zip64
// fields everywhere when zip64 is set.
func archiveBytes(t testing.TB, zip64 bool) []byte {
	t.Helper()
	defer func(f bool) { forceZip64 = f }(forceZip64)
	forceZip64 = zip64
	var b bytes.Buffer
	if _, err := WriteZip(&b, archiveSources(), Rates{BF16: 7e9, BF16Fixed3: 20e9, F16: 15e9, Disk: 6.5e9}, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// centralAt gives the offset of each central header of a valid archive.
func centralAt(t testing.TB, b []byte) []int {
	t.Helper()
	eocd := len(b) - zipEOCDLen
	start := int(le.Uint32(b[eocd+16:]))
	if start == zip32Max {
		start = int(le.Uint64(b[eocd-zip64LocatorLn-zip64EOCDLen+48:]))
	}
	var out []int
	for at := start; le.Uint32(b[at:]) == zipCentralSig; {
		out = append(out, at)
		at += zipCentralLen + int(le.Uint16(b[at+28:])) + int(le.Uint16(b[at+30:])) + int(le.Uint16(b[at+32:]))
	}
	return out
}

// localAt gives the local header offset of central header c of a
// non-Zip64 archive.
func localAt(b []byte, c int) int { return int(le.Uint32(b[c+42:])) }

func readDir(b []byte) ([]zipDirEntry, error) {
	return readZipDirectory(bytes.NewReader(b), int64(len(b)))
}

// readArchive reads b through ReadZip from a file, as the store would.
func readArchive(t *testing.T, b []byte) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "edited.oa.zip")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadZip(path)
	return err
}

// INF-MP6: OA's zip reader takes exactly what the archive's writer writes,
// with and without Zip64 fields, and finds every entry where Go's
// archive/zip does.
func TestZipReaderAcceptsTheWritersArchives(t *testing.T) {
	for _, zip64 := range []bool{false, true} {
		b := archiveBytes(t, zip64)
		dir, err := readDir(b)
		if err != nil {
			t.Fatalf("zip64=%v: %v", zip64, err)
		}
		if len(dir) != 4 || dir[0].name != archiveIndexEntry || dir[0].header != 0 {
			t.Fatalf("zip64=%v: entries %+v", zip64, dir)
		}
		for _, e := range dir[1:] {
			if e.data%packAlign != 0 {
				t.Errorf("zip64=%v: %s at %d", zip64, e.name, e.data)
			}
		}
		if err := readArchive(t, b); err != nil {
			t.Fatalf("zip64=%v: ReadZip: %v", zip64, err)
		}
	}
}

// INF-MP6: across the 16-bit wrap of the alignment field the writer puts
// at most 26 zero bytes before a local header, and the reader takes them.
func TestZipReaderTakesTheWritersGaps(t *testing.T) {
	data := []byte("aligned entry")
	gaps := 0
	for _, zip64 := range []bool{false, true} {
		for size := packAlign - 160; size <= packAlign+16; size++ {
			var b bytes.Buffer
			z := &zipWriter{w: &b, forceZip64: zip64}
			first := make([]byte, size)
			z.begin(archiveIndexEntry, int64(size), crc32.ChecksumIEEE(first), false)
			z.Write(first)
			z.begin("b", int64(len(data)), crc32.ChecksumIEEE(data), true)
			z.Write(data)
			if err := z.close(); err != nil {
				t.Fatal(err)
			}
			dir, err := readDir(b.Bytes())
			if err != nil {
				t.Fatalf("zip64=%v, first entry %d bytes: %v", zip64, size, err)
			}
			if end := dir[0].data + dir[0].size; dir[1].header > end {
				gaps++
				bad := bytes.Clone(b.Bytes())
				bad[end] = 0xaa
				if _, err := readDir(bad); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "non-zero") {
					t.Fatalf("zip64=%v, first entry %d bytes: a non-zero gap byte: %v", zip64, size, err)
				}
			}
			if dir[1].data%packAlign != 0 || !bytes.Equal(b.Bytes()[dir[1].data:dir[1].data+dir[1].size], data) {
				t.Fatalf("zip64=%v, first entry %d bytes: %+v", zip64, size, dir[1])
			}
		}
	}
	if gaps == 0 {
		t.Fatal("no layout put zero bytes before a local header")
	}
}

// INF-MP6, ruling 2026-11-22 §2 Security: OA's zip reader refuses every
// archive outside the writer's subset before it reads a file's data.
func TestZipReaderRefusesMalformedArchives(t *testing.T) {
	plain := archiveBytes(t, false)
	wide := archiveBytes(t, true)
	cases := []struct {
		name  string
		zip64 bool
		edit  func(b []byte) []byte
		want  string
	}{
		{"deflate", false, func(b []byte) []byte {
			c := centralAt(t, b)[1]
			le.PutUint16(b[c+10:], 8)
			le.PutUint16(b[localAt(b, c)+8:], 8)
			return b
		}, "not STORED"},
		{"encrypted", false, func(b []byte) []byte {
			c := centralAt(t, b)[2]
			le.PutUint16(b[c+8:], zipFlagUTF8|1)
			le.PutUint16(b[localAt(b, c)+6:], zipFlagUTF8|1)
			return b
		}, "encryption"},
		{"strong encryption", false, func(b []byte) []byte {
			c := centralAt(t, b)[2]
			le.PutUint16(b[c+8:], zipFlagUTF8|1<<6)
			return b
		}, "encryption"},
		{"data descriptor", false, func(b []byte) []byte {
			c := centralAt(t, b)[1]
			le.PutUint16(b[c+8:], zipFlagUTF8|1<<3)
			le.PutUint16(b[localAt(b, c)+6:], zipFlagUTF8|1<<3)
			return b
		}, "data descriptor"},
		{"local method differs", false, func(b []byte) []byte {
			le.PutUint16(b[localAt(b, centralAt(t, b)[1])+8:], 8)
			return b
		}, "disagrees"},
		{"local CRC differs", false, func(b []byte) []byte {
			b[localAt(b, centralAt(t, b)[3])+14] ^= 1
			return b
		}, "disagrees"},
		{"local name differs", false, func(b []byte) []byte {
			l := localAt(b, centralAt(t, b)[3])
			b[l+zipLocalLen] ^= 0x20
			return b
		}, "names"},
		{"local size differs", false, func(b []byte) []byte {
			l := localAt(b, centralAt(t, b)[3])
			le.PutUint32(b[l+22:], le.Uint32(b[l+22:])+1)
			return b
		}, "local sizes"},
		{"two sizes", false, func(b []byte) []byte {
			c := centralAt(t, b)[3]
			le.PutUint32(b[c+20:], le.Uint32(b[c+20:])+1)
			return b
		}, "one size"},
		{"overlap", false, func(b []byte) []byte {
			// The index claims the bytes of the next entry's header.
			c := centralAt(t, b)[0]
			n := le.Uint32(b[c+24:]) + 200
			le.PutUint32(b[c+20:], n)
			le.PutUint32(b[c+24:], n)
			le.PutUint32(b[18:], n)
			le.PutUint32(b[22:], n)
			return b
		}, "overlap"},
		{"two central entries for one local header", false, func(b []byte) []byte {
			cs := centralAt(t, b)
			c := cs[3]
			n := zipCentralLen + int(le.Uint16(b[c+28:]))
			dup := bytes.Clone(b[c : c+n])
			eocd := len(b) - zipEOCDLen
			out := append(append(bytes.Clone(b[:eocd]), dup...), b[eocd:]...)
			e := len(out) - zipEOCDLen
			le.PutUint16(out[e+8:], le.Uint16(out[e+8:])+1)
			le.PutUint16(out[e+10:], le.Uint16(out[e+10:])+1)
			le.PutUint32(out[e+12:], le.Uint32(out[e+12:])+uint32(n))
			return out
		}, "overlap"},
		{"entries out of order", false, func(b []byte) []byte {
			cs := centralAt(t, b)
			end := len(b) - zipEOCDLen
			out := append(bytes.Clone(b[:cs[2]]), b[cs[3]:end]...)
			out = append(out, b[cs[2]:cs[3]]...)
			return append(out, b[end:]...)
		}, "out of order"},
		{"offset past the central directory", false, func(b []byte) []byte {
			le.PutUint32(b[centralAt(t, b)[3]+42:], uint32(len(b)))
			return b
		}, "past the central directory"},
		{"unaligned entry", false, func([]byte) []byte { return unalignedArchive(t) }, "64 KiB boundary"},
		{"index header moved", false, func(b []byte) []byte {
			le.PutUint32(b[centralAt(t, b)[0]+42:], 1)
			return b
		}, "disagrees"},
		{"index not first", false, func([]byte) []byte {
			var b bytes.Buffer
			z := &zipWriter{w: &b}
			for _, name := range []string{"config.json", archiveIndexEntry} {
				z.begin(name, 2, crc32.ChecksumIEEE([]byte("{}")), false)
				z.Write([]byte("{}"))
			}
			z.close()
			return b.Bytes()
		}, "not the index"},
		{"comment", false, func(b []byte) []byte {
			le.PutUint16(b[len(b)-2:], 3)
			return append(b, "abc"...)
		}, "end record"},
		{"trailing bytes", false, func(b []byte) []byte { return append(b, 0) }, "end record"},
		{"zero bytes before the central directory", false, func(b []byte) []byte {
			cd := centralAt(t, b)[0]
			out := append(append(bytes.Clone(b[:cd]), 0, 0, 0, 0), b[cd:]...)
			e := len(out) - zipEOCDLen
			le.PutUint32(out[e+16:], le.Uint32(out[e+16:])+4)
			return out
		}, "leave a gap"},
		{"prepended bytes", false, func(b []byte) []byte { return append([]byte("MZ"), b...) }, "does not end"},
		{"multi-disk", false, func(b []byte) []byte {
			le.PutUint16(b[len(b)-zipEOCDLen+4:], 1)
			return b
		}, "multi-disk"},
		{"entry count", false, func(b []byte) []byte {
			e := len(b) - zipEOCDLen
			le.PutUint16(b[e+8:], 3)
			le.PutUint16(b[e+10:], 3)
			return b
		}, "after the last central entry"},
		{"directory size", false, func(b []byte) []byte {
			e := len(b) - zipEOCDLen
			le.PutUint32(b[e+12:], le.Uint32(b[e+12:])-1)
			return b
		}, "does not end"},
		{"marker without Zip64", false, func(b []byte) []byte {
			c := centralAt(t, b)[3]
			le.PutUint32(b[c+20:], zip32Max)
			le.PutUint32(b[c+24:], zip32Max)
			return b
		}, "Zip64"},
		{"Zip64 field without marker", false, func(b []byte) []byte {
			// Rename the zipalign field of the last local header to Zip64.
			l := localAt(b, centralAt(t, b)[3])
			x := l + zipLocalLen + int(le.Uint16(b[l+26:]))
			le.PutUint16(b[x:], zipZip64ID)
			return b
		}, "local sizes"},
		{"Zip64 locator offset", true, func(b []byte) []byte {
			loc := len(b) - zipEOCDLen - zip64LocatorLn
			le.PutUint64(b[loc+8:], le.Uint64(b[loc+8:])-1)
			return b
		}, "locator"},
		{"Zip64 record disks", true, func(b []byte) []byte {
			rec := len(b) - zipEOCDLen - zip64LocatorLn - zip64EOCDLen
			le.PutUint64(b[rec+24:], le.Uint64(b[rec+24:])+1)
			return b
		}, "Zip64 end record"},
		{"Zip64 record against the end record", true, func(b []byte) []byte {
			le.PutUint16(b[len(b)-zipEOCDLen+8:], 3)
			le.PutUint16(b[len(b)-zipEOCDLen+10:], 3)
			return b
		}, "disagrees"},
		{"Zip64 record size", true, func(b []byte) []byte {
			rec := len(b) - zipEOCDLen - zip64LocatorLn - zip64EOCDLen
			le.PutUint64(b[rec+4:], 45)
			return b
		}, "Zip64 end record"},
		{"central Zip64 field length", true, func(b []byte) []byte {
			c := centralAt(t, b)[2]
			x := c + zipCentralLen + int(le.Uint16(b[c+28:]))
			le.PutUint16(b[x+2:], 16)
			return b
		}, ""},
		{"local Zip64 sizes", true, func(b []byte) []byte {
			cs := centralAt(t, b)
			c := cs[2]
			x := c + zipCentralLen + int(le.Uint16(b[c+28:]))
			l := int(le.Uint64(b[x+4+16:]))
			lx := l + zipLocalLen + int(le.Uint16(b[l+26:]))
			le.PutUint64(b[lx+4:], le.Uint64(b[lx+4:])+1)
			return b
		}, "Zip64 sizes"},
		{"extra field overrun", false, func(b []byte) []byte {
			l := localAt(b, centralAt(t, b)[3])
			x := l + zipLocalLen + int(le.Uint16(b[l+26:]))
			le.PutUint16(b[x+2:], 0xffff)
			return b
		}, "overruns"},
		{"index CRC-32", false, func(b []byte) []byte {
			b[zipLocalLen+len(archiveIndexEntry)+5] ^= 1
			return b
		}, "CRC-32"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := plain
			if c.zip64 {
				src = wide
			}
			b := c.edit(bytes.Clone(src))
			err := readArchive(t, b)
			if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("ReadZip: %v, want ErrCorrupt naming %q", err, c.want)
			}
		})
	}
}

// unalignedArchive is a valid archive but for its third file entry, whose
// data does not start on a 64 KiB boundary.
func unalignedArchive(t *testing.T) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.oa.zip")
	if err := os.WriteFile(path, archiveBytes(t, false), 0o600); err != nil {
		t.Fatal(err)
	}
	archive, entries := archiveParts(t, path)
	body, err := json.Marshal(archive)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	z := &zipWriter{w: &b}
	z.begin(archiveIndexEntry, int64(len(body)), crc32.ChecksumIEEE(body), false)
	z.Write(body)
	for i, e := range entries {
		z.begin(e.name, int64(len(e.data)), crc32.ChecksumIEEE(e.data), i != 2)
		z.Write(e.data)
	}
	if err := z.close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// INF-MP6: no truncation of a valid archive reads, and none panics.
func TestZipReaderRefusesEveryTruncation(t *testing.T) {
	for _, zip64 := range []bool{false, true} {
		b := archiveBytes(t, zip64)
		for n := 0; n < len(b); n += 1 + n/64 {
			if _, err := readDir(b[:n]); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("zip64=%v, %d of %d bytes: %v", zip64, n, len(b), err)
			}
		}
	}
}

// INF-MP6: random byte changes to an archive's zip records either leave an
// archive the reader accepts with every entry inside the file, apart and
// in order, or are refused as ErrCorrupt; none panics. The same property
// runs open-ended as FuzzZipDirectory.
func TestZipReaderSurvivesRandomEdits(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 11))
	for _, zip64 := range []bool{false, true} {
		src := archiveBytes(t, zip64)
		hot := zipRecordBytes(t, src)
		for range 3000 {
			b := bytes.Clone(src)
			for range 1 + rng.IntN(3) {
				b[hot[rng.IntN(len(hot))]] = byte(rng.Uint32())
			}
			checkDirectory(t, b)
		}
	}
}

// zipRecordBytes lists the offsets of the bytes of an archive's zip
// records: local headers, central headers and end records.
func zipRecordBytes(t testing.TB, b []byte) []int {
	t.Helper()
	dir, err := readDir(b)
	if err != nil {
		t.Fatal(err)
	}
	var out []int
	add := func(from, to int) {
		for i := from; i < to; i++ {
			out = append(out, i)
		}
	}
	for _, e := range dir {
		add(int(e.header), int(e.header)+zipLocalLen+len(e.name)+24)
	}
	cs := centralAt(t, b)
	add(cs[0], len(b))
	return out
}

// checkDirectory asserts the reader's property on b.
func checkDirectory(t testing.TB, b []byte) {
	dir, err := readDir(b)
	if err != nil {
		if !errors.Is(err, ErrCorrupt) {
			t.Fatalf("refusal is not ErrCorrupt: %v", err)
		}
		return
	}
	end := int64(0)
	for i, e := range dir {
		if e.header < end || e.data < e.header+zipLocalLen || e.size < 0 || e.data+e.size > int64(len(b)) {
			t.Fatalf("entry %d %+v accepted out of place (previous end %d, file %d)", i, e, end, len(b))
		}
		end = e.data + e.size
	}
}

func FuzzZipDirectory(f *testing.F) {
	f.Add(archiveBytes(f, false))
	f.Add(archiveBytes(f, true))
	f.Fuzz(func(t *testing.T, b []byte) { checkDirectory(t, b) })
}
