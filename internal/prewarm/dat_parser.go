package prewarm

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ianperez/retrocache/internal/storage"
)

// DATGame represents a parsed game/machine record from a ClrMamePro or Logiqx XML .dat file.
type DATGame struct {
	Name         string
	Description  string
	CloneOf      string
	IsBIOS       bool
	Developer    string
	Publisher    string
	ReleaseYear  string
	ReleaseMonth string
	Genre        string
	Roms         []storage.RomHash
}

// WalkDATSource opens either a plain .dat file or a .zip archive containing one or more .dat files,
// enforcing segment-based zip-slip rejection, macOS AppleDouble filtering, and per-entry + cumulative
// uncompressed size budgets. Shared by ImportLibretro and TrickleManager.
func WalkDATSource(
	ctx context.Context,
	filePath string,
	maxEntryBytes int64,
	maxArchiveBytes int64,
	explicitFile bool,
	fn func(entryName string, r io.Reader) error,
) error {
	if maxEntryBytes <= 0 {
		maxEntryBytes = defaultDATEntryMaxBytes
	}
	if maxArchiveBytes <= 0 {
		maxArchiveBytes = defaultDATArchiveMaxBytes
	}

	if !strings.EqualFold(filepath.Ext(filePath), ".zip") {
		f, err := os.Open(filePath)
		if err != nil {
			return err
		}
		defer f.Close()
		lr := &cappedReader{r: f, limit: maxEntryBytes}
		err = fn(filepath.Base(filePath), lr)
		if errors.Is(err, errStopDAT) {
			return nil
		}
		if lr.exceeded {
			return fmt.Errorf("dat file %q exceeds max size (%d bytes)", filePath, maxEntryBytes)
		}
		return err
	}

	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return fmt.Errorf("open zip %q: %w", filePath, err)
	}
	defer zr.Close()

	var (
		datEntries int
		totalRead  int64
	)
	for _, zf := range zr.File {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if zf.FileInfo().IsDir() {
			continue
		}
		cleanName, ok := sanitizeZipDATEntry(zf.Name)
		if !ok {
			if isZipSlipPath(zf.Name) {
				return fmt.Errorf("unsafe zip entry path %q in %q", zf.Name, filePath)
			}
			continue
		}
		if !strings.EqualFold(path.Ext(cleanName), ".dat") {
			continue
		}

		datEntries++
		remaining := maxArchiveBytes - totalRead
		if remaining <= 0 {
			return fmt.Errorf("zip %q exceeds cumulative uncompressed limit (%d bytes)", filePath, maxArchiveBytes)
		}
		entryLimit := min(maxEntryBytes, remaining)

		rc, err := zf.Open()
		if err != nil {
			return fmt.Errorf("open zip entry %q: %w", cleanName, err)
		}
		lr := &cappedReader{r: rc, limit: entryLimit}
		callErr := fn(path.Base(cleanName), lr)
		_ = rc.Close()
		totalRead += lr.n

		if lr.exceeded {
			return fmt.Errorf("zip entry %q in %q exceeds size limit", cleanName, filePath)
		}
		if errors.Is(callErr, errStopDAT) {
			return nil
		}
		if callErr != nil {
			return callErr
		}
	}

	if datEntries == 0 && explicitFile {
		return fmt.Errorf("no .dat files found inside %q", filePath)
	}
	return nil
}

// StreamDAT auto-detects Logiqx XML vs. ClrMamePro text .dat format (skipping optional UTF-8 BOM
// and leading whitespace) and streams header/game records in O(1) memory.
func StreamDAT(r io.Reader, onHeader func(name string) error, onGame func(DATGame) error) error {
	br := bufio.NewReaderSize(r, 64*1024)

	// Strip optional UTF-8 BOM (0xEF 0xBB 0xBF).
	if bom, err := br.Peek(3); err == nil && len(bom) == 3 && bom[0] == 0xEF && bom[1] == 0xBB && bom[2] == 0xBF {
		_, _ = br.Discard(3)
	}

	// Skip leading whitespace to peek first significant byte.
	for {
		b, err := br.ReadByte()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if !isASCIIWhitespace(b) {
			_ = br.UnreadByte()
			if b == '<' {
				return streamLogiqxXMLDAT(br, onHeader, onGame)
			}
			return streamClrMameProDAT(br, onHeader, onGame)
		}
	}
}

type logiqxHeaderXML struct {
	Name string `xml:"name"`
}

type logiqxGameXML struct {
	Name         string         `xml:"name,attr"`
	CloneOf      string         `xml:"cloneof,attr"`
	IsBIOS       string         `xml:"isbios,attr"`
	IsDevice     string         `xml:"isdevice,attr"`
	IsMechanical string         `xml:"ismechanical,attr"`
	Description  string         `xml:"description"`
	Year         string         `xml:"year"`
	Manufacturer string         `xml:"manufacturer"`
	Genre        string         `xml:"genre"`
	Roms         []logiqxRomXML `xml:"rom"`
	Disks        []logiqxRomXML `xml:"disk"`
}

type logiqxRomXML struct {
	Name   string `xml:"name,attr"`
	Size   string `xml:"size,attr"`
	CRC    string `xml:"crc,attr"`
	MD5    string `xml:"md5,attr"`
	SHA1   string `xml:"sha1,attr"`
	Status string `xml:"status,attr"`
}

func streamLogiqxXMLDAT(r io.Reader, onHeader func(name string) error, onGame func(DATGame) error) error {
	dec := xml.NewDecoder(r)
	dec.Entity = xml.HTMLEntity
	dec.CharsetReader = datCharsetReader

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("parse logiqx xml dat: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}

		switch strings.ToLower(se.Name.Local) {
		case "header":
			var hdr logiqxHeaderXML
			if err := dec.DecodeElement(&hdr, &se); err != nil {
				return fmt.Errorf("decode logiqx <header>: %w", err)
			}
			if onHeader != nil {
				if err := onHeader(strings.TrimSpace(hdr.Name)); err != nil {
					return err
				}
			}

		case "game", "machine":
			var xg logiqxGameXML
			if err := dec.DecodeElement(&xg, &se); err != nil {
				return fmt.Errorf("decode logiqx <%s>: %w", se.Name.Local, err)
			}
			// Skip MAME internal chip/device and mechanical entries.
			if strings.EqualFold(xg.IsDevice, "yes") || strings.EqualFold(xg.IsMechanical, "yes") {
				continue
			}

			g := DATGame{
				Name:        strings.TrimSpace(xg.Name),
				Description: strings.TrimSpace(xg.Description),
				CloneOf:     strings.TrimSpace(xg.CloneOf),
				IsBIOS:      strings.EqualFold(strings.TrimSpace(xg.IsBIOS), "yes"),
				Developer:   strings.TrimSpace(xg.Manufacturer),
				ReleaseYear: strings.TrimSpace(xg.Year),
				Genre:       strings.TrimSpace(xg.Genre),
			}
			appendRoms := func(list []logiqxRomXML) {
				for _, xr := range list {
					if strings.EqualFold(strings.TrimSpace(xr.Status), "nodump") {
						continue
					}
					rh := storage.RomHash{
						RomFilename: strings.TrimSpace(xr.Name),
						CRC32:       strings.TrimSpace(xr.CRC),
						MD5:         strings.TrimSpace(xr.MD5),
						SHA1:        strings.TrimSpace(xr.SHA1),
						Source:      "libretro",
					}
					if sz, err := strconv.ParseInt(strings.TrimSpace(xr.Size), 10, 64); err == nil && sz > 0 {
						rh.RomSize = sz
					}
					if rh.CRC32 != "" || rh.MD5 != "" || rh.SHA1 != "" || rh.RomFilename != "" {
						g.Roms = append(g.Roms, rh)
					}
				}
			}
			appendRoms(xg.Roms)
			appendRoms(xg.Disks)

			if g.Name != "" || g.Description != "" || len(g.Roms) > 0 {
				if onGame != nil {
					if err := onGame(g); err != nil {
						return err
					}
				}
			}
		}
	}
}

// datCharsetReader converts ISO-8859-1 / Latin-1 and Windows-1252 XML streams to UTF-8
// without external dependencies (common in Redump and older Logiqx XML DATs).
func datCharsetReader(charset string, input io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(charset)) {
	case "utf-8", "utf8", "us-ascii", "ascii":
		return input, nil
	case "iso-8859-1", "iso8859-1", "latin1", "latin-1", "windows-1252", "cp1252":
		return &win1252ToUTF8Reader{src: input}, nil
	default:
		return nil, fmt.Errorf("unsupported xml charset %q", charset)
	}
}

var cp1252Extra = [32]rune{
	0x20AC, 0x0081, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021,
	0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0x008D, 0x017D, 0x008F,
	0x0090, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
	0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0x009D, 0x017E, 0x0178,
}

type win1252ToUTF8Reader struct {
	src        io.Reader
	buf        bytes.Buffer
	raw        [4096]byte
	pendingErr error
}

func (r *win1252ToUTF8Reader) Read(p []byte) (int, error) {
	if r.buf.Len() > 0 {
		n, _ := r.buf.Read(p)
		if r.buf.Len() == 0 && r.pendingErr != nil {
			err := r.pendingErr
			r.pendingErr = nil
			return n, err
		}
		return n, nil
	}
	if r.pendingErr != nil {
		err := r.pendingErr
		r.pendingErr = nil
		return 0, err
	}
	n, err := r.src.Read(r.raw[:])
	if n > 0 {
		var enc [utf8.UTFMax]byte
		for _, b := range r.raw[:n] {
			var ru rune
			switch {
			case b < 0x80:
				r.buf.WriteByte(b)
				continue
			case b >= 0x80 && b <= 0x9F:
				ru = cp1252Extra[b-0x80]
			default:
				ru = rune(b)
			}
			w := utf8.EncodeRune(enc[:], ru)
			r.buf.Write(enc[:w])
		}
		readN, _ := r.buf.Read(p)
		if r.buf.Len() == 0 {
			return readN, err
		}
		r.pendingErr = err
		return readN, nil
	}
	return 0, err
}

func streamClrMameProDAT(br *bufio.Reader, onHeader func(name string) error, onGame func(DATGame) error) error {
	tok := &datTokenizer{r: br}

	for {
		t, err := tok.next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}

		switch strings.ToLower(t) {
		case "clrmamepro":
			if err := tok.expect("("); err != nil {
				return err
			}
			var headerName string
			for {
				k, err := tok.next()
				if err != nil {
					return err
				}
				if k == ")" {
					break
				}
				v, err := tok.next()
				if err != nil {
					return err
				}
				if v == "(" {
					if err := tok.skipBlock(); err != nil {
						return err
					}
					continue
				}
				if strings.EqualFold(k, "name") && headerName == "" {
					headerName = v
				}
			}
			if onHeader != nil {
				if err := onHeader(strings.TrimSpace(headerName)); err != nil {
					return err
				}
			}

		case "game", "machine":
			if err := tok.expect("("); err != nil {
				return err
			}
			var g DATGame
			for {
				k, err := tok.next()
				if err != nil {
					return err
				}
				if k == ")" {
					break
				}
				switch strings.ToLower(k) {
				case "rom", "disk":
					if err := tok.expect("("); err != nil {
						return err
					}
					rh, ok, err := parseDATRomBlock(tok)
					if err != nil {
						return err
					}
					if ok && (rh.CRC32 != "" || rh.MD5 != "" || rh.SHA1 != "" || rh.RomFilename != "") {
						g.Roms = append(g.Roms, rh)
					}
				default:
					v, err := tok.next()
					if err != nil {
						return err
					}
					if v == "(" {
						if err := tok.skipBlock(); err != nil {
							return err
						}
						continue
					}
					switch strings.ToLower(k) {
					case "name":
						g.Name = v
					case "description":
						g.Description = v
					case "cloneof":
						g.CloneOf = v
					case "developer", "manufacturer":
						g.Developer = v
					case "publisher":
						g.Publisher = v
					case "releaseyear", "year":
						g.ReleaseYear = v
					case "releasemonth":
						g.ReleaseMonth = v
					case "genre":
						g.Genre = v
					}
				}
			}
			if g.Name != "" || g.Description != "" || len(g.Roms) > 0 {
				if onGame != nil {
					if err := onGame(g); err != nil {
						return err
					}
				}
			}
		}
	}
}

func parseDATRomBlock(tok *datTokenizer) (storage.RomHash, bool, error) {
	rh := storage.RomHash{Source: "libretro"}
	nodump := false
	for {
		k, err := tok.next()
		if err != nil {
			return rh, false, err
		}
		if k == ")" {
			return rh, !nodump, nil
		}
		v, err := tok.next()
		if err != nil {
			return rh, false, err
		}
		if v == "(" {
			if err := tok.skipBlock(); err != nil {
				return rh, false, err
			}
			continue
		}
		switch strings.ToLower(k) {
		case "name":
			rh.RomFilename = v
		case "size":
			if sz, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && sz > 0 {
				rh.RomSize = sz
			}
		case "crc":
			rh.CRC32 = v
		case "md5":
			rh.MD5 = v
		case "sha1":
			rh.SHA1 = v
		case "flags", "status":
			if strings.EqualFold(strings.TrimSpace(v), "nodump") {
				nodump = true
			}
		}
	}
}

type datTokenizer struct {
	r *bufio.Reader
}

func (t *datTokenizer) expect(want string) error {
	got, err := t.next()
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("expected %q in DAT, got %q", want, got)
	}
	return nil
}

func (t *datTokenizer) skipBlock() error {
	depth := 1
	for depth > 0 {
		tok, err := t.next()
		if err != nil {
			return err
		}
		if tok == "(" {
			depth++
		} else if tok == ")" {
			depth--
		}
	}
	return nil
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func (t *datTokenizer) next() (string, error) {
	for {
		b, err := t.r.ReadByte()
		if err != nil {
			return "", err
		}
		if b == '#' {
			for {
				cb, cerr := t.r.ReadByte()
				if cerr != nil {
					if errors.Is(cerr, io.EOF) {
						return "", io.EOF
					}
					return "", cerr
				}
				if cb == '\n' {
					break
				}
			}
			continue
		}
		if isASCIIWhitespace(b) {
			continue
		}
		if b == '(' || b == ')' {
			return string(b), nil
		}
		if b == '"' {
			var buf strings.Builder
			for {
				cb, cerr := t.r.ReadByte()
				if cerr != nil {
					if errors.Is(cerr, io.EOF) {
						return buf.String(), nil
					}
					return "", cerr
				}
				if cb == '\\' {
					nb, nerr := t.r.ReadByte()
					if nerr != nil {
						if errors.Is(nerr, io.EOF) {
							return buf.String(), nil
						}
						return "", nerr
					}
					buf.WriteByte(nb)
					continue
				}
				if cb == '"' {
					return buf.String(), nil
				}
				buf.WriteByte(cb)
			}
		}

		var buf strings.Builder
		buf.WriteByte(b)
		for {
			cb, cerr := t.r.ReadByte()
			if cerr != nil {
				if errors.Is(cerr, io.EOF) {
					return buf.String(), nil
				}
				return "", cerr
			}
			if isASCIIWhitespace(cb) || cb == '(' || cb == ')' || cb == '"' {
				_ = t.r.UnreadByte()
				return buf.String(), nil
			}
			buf.WriteByte(cb)
		}
	}
}
