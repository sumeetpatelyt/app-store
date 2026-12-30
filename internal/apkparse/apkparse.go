// Package apkparse extracts listing metadata (package, label, versions, icon,
// size, SHA-256) from an APK file using shogo82148/androidbinary, with WebP/JPEG
// decoding and a pure-Go AXML/ARSC fallback for modern obfuscated and adaptive icons.
package apkparse

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/shogo82148/androidbinary"
	"github.com/shogo82148/androidbinary/apk"
	_ "golang.org/x/image/webp"
)

// ErrNotAPK indicates the file could not be parsed as an Android package.
var ErrNotAPK = errors.New("apkparse: not a valid APK")

// Info is everything the upload flow needs from an APK.
type Info struct {
	Package     string
	Label       string
	VersionName string
	VersionCode int64
	SizeBytes   int64
	SHA256      string
	IconPNG     []byte
}

// Parse reads metadata from the APK at path. The path must hold the complete
// file (not a pipe); callers pass a temp file holding the uploaded bytes.
func Parse(path string) (info Info, err error) {
	// Some library accessors panic on malformed inputs; convert to errors.
	defer func() {
		if r := recover(); r != nil {
			info, err = Info{}, fmt.Errorf("%w: panic: %v", ErrNotAPK, r)
		}
	}()

	f, err := os.Open(path)
	if err != nil {
		return Info{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Info{}, err
	}
	info.SizeBytes = st.Size()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return Info{}, err
	}
	info.SHA256 = hex.EncodeToString(h.Sum(nil))

	pkgFile, err := apk.OpenFile(path)
	if err != nil {
		return Info{}, fmt.Errorf("%w: %v", ErrNotAPK, err)
	}
	defer pkgFile.Close()

	info.Package = pkgFile.PackageName()
	if info.Package == "" {
		return Info{}, ErrNotAPK
	}

	m := pkgFile.Manifest()
	if vn, err := m.VersionName.String(); err == nil {
		info.VersionName = vn
	}
	if code, err := m.VersionCode.Int32(); err == nil {
		info.VersionCode = int64(code)
	}
	if info.VersionCode == 0 {
		// versionCode is mandatory in real manifests; zero means unparsed.
		info.VersionCode = 1
	}

	if label, err := pkgFile.Label(nil); err == nil && label != "" {
		info.Label = label
	}
	if info.Label == "" {
		info.Label = info.Package
	}

	if img := extractIconWithAndroidBinary(pkgFile); img != nil {
		info.IconPNG = encodePNG(img)
	}
	if len(info.IconPNG) == 0 {
		if img := extractIconFallback(path); img != nil {
			info.IconPNG = encodePNG(img)
		}
	}
	return info, nil
}

func encodePNG(img image.Image) []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil
	}
	return buf.Bytes()
}

func extractIconWithAndroidBinary(pkgFile *apk.Apk) (img image.Image) {
	defer func() {
		if recover() != nil {
			img = nil
		}
	}()
	// Try highest densities first so raster mipmaps win over anydpi XMLs.
	configs := []*androidbinary.ResTableConfig{
		{Density: 640}, // xxxhdpi
		{Density: 480}, // xxhdpi
		{Density: 320}, // xhdpi
		{Density: 240}, // hdpi
		{Density: 160}, // mdpi
		nil,
	}
	for _, cfg := range configs {
		if candidate, err := pkgFile.Icon(cfg); err == nil && candidate != nil {
			b := candidate.Bounds()
			if b.Dx() > 0 && b.Dy() > 0 {
				return candidate
			}
		}
	}
	return nil
}

// ─── Pure-Go AXML / ARSC Icon Fallback ───────────────────────────────────────
// Handles AAPT2-shortened names (e.g. res/Mv.webp), resource reference chains
// (type 0x01 -> type 0x01 -> file path), roundIcon fallbacks, and basic
// <adaptive-icon> compositing.

const (
	chunkStringPool  = 0x0001
	chunkTable       = 0x0002
	chunkXMLStartTag = 0x0102
	chunkTablePkg    = 0x0200
	chunkTableType   = 0x0201

	resTypeRef      = 0x01
	resTypeString   = 0x03
	resTypeColorEnd = 0x1f
	resTypeColorBeg = 0x1c

	flagComplex = 0x0001
	flagSparse  = 0x0002 // RES_TABLE_TYPE_SPEC / TYPE_FLAG_SPARSE (API 28+)
	flagUTF8    = 1 << 8

	noEntry = 0xffffffff
)

type resVal struct {
	typ  uint8
	data uint32
}

type resCandidate struct {
	dpi  uint16
	sdk  uint16
	val  resVal
	path string // set when typ == resTypeString
}

type arscTable struct {
	globalStrs []string
	// entries[resID] -> list of candidates across configurations
	entries map[uint32][]resCandidate
}

func extractIconFallback(path string) (img image.Image) {
	defer func() {
		if recover() != nil {
			img = nil
		}
	}()
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil
	}
	defer zr.Close()

	files := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		files[f.Name] = f
	}

	manifestData, err := readZipBytes(files["AndroidManifest.xml"], 8<<20)
	if err != nil || len(manifestData) == 0 {
		return nil
	}
	iconIDs := parseManifestIconIDs(manifestData)
	if len(iconIDs) == 0 {
		return nil
	}

	arscData, err := readZipBytes(files["resources.arsc"], 128<<20)
	if err != nil || len(arscData) == 0 {
		return nil
	}
	tbl := parseARSC(arscData)
	if tbl == nil {
		return nil
	}

	// Prefer raster images first across icon, then roundIcon.
	if best := tbl.bestRasterImage(iconIDs, files); best != nil {
		return best
	}
	// Fallback: composite <adaptive-icon> XML if present.
	for _, id := range iconIDs {
		for _, xmlPath := range tbl.resolveStrings(id, ".xml", 0, map[uint32]bool{}) {
			xmlData, err := readZipBytes(files[xmlPath], 512<<10)
			if err != nil {
				continue
			}
			if comp := compositeAdaptiveIcon(xmlData, tbl, files); comp != nil {
				return comp
			}
		}
	}
	return nil
}

func readZipBytes(zf *zip.File, maxBytes int64) ([]byte, error) {
	if zf == nil {
		return nil, os.ErrNotExist
	}
	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, maxBytes))
}

func parseStringPool(buf []byte, off int) ([]string, int) {
	if off+28 > len(buf) {
		return nil, len(buf)
	}
	ct := binary.LittleEndian.Uint16(buf[off:])
	chsz := int(binary.LittleEndian.Uint16(buf[off+2:]))
	csz := int(binary.LittleEndian.Uint32(buf[off+4:]))
	if ct != chunkStringPool || csz <= 0 || off+csz > len(buf) || chsz < 28 {
		return nil, off + max(csz, 1)
	}
	scnt := int(binary.LittleEndian.Uint32(buf[off+8:]))
	flags := binary.LittleEndian.Uint32(buf[off+16:])
	sstart := int(binary.LittleEndian.Uint32(buf[off+20:]))
	utf8 := (flags & flagUTF8) != 0

	if off+chsz+scnt*4 > off+csz || sstart >= csz {
		return nil, off + csz
	}
	base := off + sstart
	end := off + csz
	out := make([]string, scnt)
	for i := 0; i < scnt; i++ {
		so := int(binary.LittleEndian.Uint32(buf[off+chsz+i*4:]))
		p := base + so
		if p < base || p >= end {
			continue
		}
		if utf8 {
			_, p = readLen8(buf, p, end)
			blen, p := readLen8(buf, p, end)
			if p+blen <= end && blen >= 0 {
				out[i] = string(buf[p : p+blen])
			}
		} else {
			ulen, p := readLen16(buf, p, end)
			nbytes := ulen * 2
			if p+nbytes <= end && nbytes >= 0 {
				out[i] = decodeUTF16LE(buf[p : p+nbytes])
			}
		}
	}
	return out, end
}

func readLen8(buf []byte, p, end int) (int, int) {
	if p >= end {
		return 0, end
	}
	l := int(buf[p])
	p++
	if l&0x80 != 0 {
		if p >= end {
			return 0, end
		}
		l = ((l & 0x7f) << 8) | int(buf[p])
		p++
	}
	return l, p
}

func readLen16(buf []byte, p, end int) (int, int) {
	if p+2 > end {
		return 0, end
	}
	l := int(binary.LittleEndian.Uint16(buf[p:]))
	p += 2
	if l&0x8000 != 0 {
		if p+2 > end {
			return 0, end
		}
		l = ((l & 0x7fff) << 16) | int(binary.LittleEndian.Uint16(buf[p:]))
		p += 2
	}
	return l, p
}

func decodeUTF16LE(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	var sb strings.Builder
	sb.Grow(len(u))
	for i := 0; i < len(u); i++ {
		r := rune(u[i])
		if r >= 0xd800 && r <= 0xdbff && i+1 < len(u) && u[i+1] >= 0xdc00 && u[i+1] <= 0xdfff {
			i++
			r = 0x10000 + ((r - 0xd800) << 10) + (rune(u[i]) - 0xdc00)
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

func parseManifestIconIDs(buf []byte) []uint32 {
	if len(buf) < 8 {
		return nil
	}
	pos := int(binary.LittleEndian.Uint16(buf[2:]))
	var strs []string
	var iconID, roundID uint32
	for pos+8 <= len(buf) {
		ct := binary.LittleEndian.Uint16(buf[pos:])
		csz := int(binary.LittleEndian.Uint32(buf[pos+4:]))
		if csz <= 0 || pos+csz > len(buf) {
			break
		}
		if ct == chunkStringPool {
			strs, _ = parseStringPool(buf, pos)
		} else if ct == chunkXMLStartTag && csz >= 36 {
			nameIdx := int(binary.LittleEndian.Uint32(buf[pos+20:]))
			if nameIdx >= 0 && nameIdx < len(strs) && strs[nameIdx] == "application" {
				attrStart := int(binary.LittleEndian.Uint16(buf[pos+24:]))
				attrSize := int(binary.LittleEndian.Uint16(buf[pos+26:]))
				attrCnt := int(binary.LittleEndian.Uint16(buf[pos+28:]))
				if attrSize < 20 {
					break
				}
				for i := 0; i < attrCnt; i++ {
					ap := pos + 16 + attrStart + i*attrSize
					if ap+20 > pos+csz {
						break
					}
					aNameIdx := int(binary.LittleEndian.Uint32(buf[ap+4:]))
					aType := buf[ap+15]
					aData := binary.LittleEndian.Uint32(buf[ap+16:])
					if aNameIdx < 0 || aNameIdx >= len(strs) || aType != resTypeRef || aData == 0 {
						continue
					}
					switch strs[aNameIdx] {
					case "icon":
						iconID = aData
					case "roundIcon":
						roundID = aData
					}
				}
				break
			}
		}
		pos += csz
	}
	var out []uint32
	if iconID != 0 {
		out = append(out, iconID)
	}
	if roundID != 0 && roundID != iconID {
		out = append(out, roundID)
	}
	return out
}

func parseARSC(buf []byte) *arscTable {
	if len(buf) < 12 {
		return nil
	}
	if binary.LittleEndian.Uint16(buf[0:]) != chunkTable {
		return nil
	}
	hsz := int(binary.LittleEndian.Uint16(buf[2:]))
	gstrs, p := parseStringPool(buf, hsz)
	if len(gstrs) == 0 {
		return nil
	}
	tbl := &arscTable{
		globalStrs: gstrs,
		entries:    make(map[uint32][]resCandidate, 64),
	}
	for p+8 <= len(buf) {
		ct := binary.LittleEndian.Uint16(buf[p:])
		chsz := int(binary.LittleEndian.Uint16(buf[p+2:]))
		csz := int(binary.LittleEndian.Uint32(buf[p+4:]))
		if csz <= 0 || p+csz > len(buf) {
			break
		}
		if ct == chunkTablePkg && chsz >= 268 {
			pkgID := binary.LittleEndian.Uint32(buf[p+8:])
			pp := p + chsz
			pend := p + csz
			for pp+8 <= pend {
				sct := binary.LittleEndian.Uint16(buf[pp:])
				schsz := int(binary.LittleEndian.Uint16(buf[pp+2:]))
				scsz := int(binary.LittleEndian.Uint32(buf[pp+4:]))
				if scsz <= 0 || pp+scsz > pend {
					break
				}
				if sct == chunkTableType && schsz >= 28 {
					tid := uint32(buf[pp+8])
					tflags := buf[pp+9]
					ecnt := int(binary.LittleEndian.Uint32(buf[pp+12:]))
					estart := int(binary.LittleEndian.Uint32(buf[pp+16:]))
					cfgOff := pp + 20
					cfgSize := int(binary.LittleEndian.Uint32(buf[cfgOff:]))
					var dpi, sdk uint16
					if cfgSize >= 16 && cfgOff+16 <= pp+schsz {
						dpi = binary.LittleEndian.Uint16(buf[cfgOff+14:])
					}
					if cfgSize >= 26 && cfgOff+26 <= pp+schsz {
						sdk = binary.LittleEndian.Uint16(buf[cfgOff+24:])
					}
					isSparse := (tflags & flagSparse) != 0
					baseEntry := pp + estart
					typeEnd := pp + scsz

					if isSparse {
						for i := 0; i < ecnt; i++ {
							ip := pp + schsz + i*4
							if ip+4 > typeEnd {
								break
							}
							ei := uint32(binary.LittleEndian.Uint16(buf[ip:]))
							eoff := int(binary.LittleEndian.Uint16(buf[ip+2:])) * 4
							rid := (pkgID << 24) | (tid << 16) | ei
							tbl.readEntry(buf, baseEntry+eoff, typeEnd, rid, dpi, sdk)
						}
					} else {
						for i := 0; i < ecnt; i++ {
							ip := pp + schsz + i*4
							if ip+4 > typeEnd {
								break
							}
							eoff := binary.LittleEndian.Uint32(buf[ip:])
							if eoff == noEntry {
								continue
							}
							rid := (pkgID << 24) | (tid << 16) | uint32(i)
							tbl.readEntry(buf, baseEntry+int(eoff), typeEnd, rid, dpi, sdk)
						}
					}
				}
				pp += scsz
			}
		}
		p += csz
	}
	return tbl
}

func (t *arscTable) readEntry(buf []byte, ep, limit int, rid uint32, dpi, sdk uint16) {
	if ep < 0 || ep+8 > limit {
		return
	}
	esz := int(binary.LittleEndian.Uint16(buf[ep:]))
	eflags := binary.LittleEndian.Uint16(buf[ep+2:])
	if eflags&flagComplex != 0 || ep+esz+8 > limit {
		return
	}
	vt := buf[ep+esz+3]
	vd := binary.LittleEndian.Uint32(buf[ep+esz+4:])
	c := resCandidate{dpi: dpi, sdk: sdk, val: resVal{typ: vt, data: vd}}
	if vt == resTypeString && int(vd) < len(t.globalStrs) {
		c.path = t.globalStrs[vd]
	}
	t.entries[rid] = append(t.entries[rid], c)
}

func isRasterPath(p string) bool {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".png", ".webp", ".jpg", ".jpeg":
		return true
	default:
		return false
	}
}

func (t *arscTable) resolveStrings(rid uint32, suffix string, depth int, seen map[uint32]bool) []string {
	if depth > 8 || seen[rid] {
		return nil
	}
	seen[rid] = true
	var out []string
	for _, c := range t.entries[rid] {
		switch c.val.typ {
		case resTypeString:
			if c.path == "" {
				continue
			}
			if suffix == "" || strings.HasSuffix(strings.ToLower(c.path), suffix) {
				out = append(out, c.path)
			}
		case resTypeRef:
			if c.val.data != 0 {
				out = append(out, t.resolveStrings(c.val.data, suffix, depth+1, seen)...)
			}
		}
	}
	return out
}

func (t *arscTable) resolveColor(rid uint32, depth int, seen map[uint32]bool) (color.Color, bool) {
	if depth > 8 || seen[rid] {
		return nil, false
	}
	seen[rid] = true
	for _, c := range t.entries[rid] {
		if c.val.typ >= resTypeColorBeg && c.val.typ <= resTypeColorEnd {
			return argbColor(c.val.data), true
		}
		if c.val.typ == resTypeRef && c.val.data != 0 {
			if col, ok := t.resolveColor(c.val.data, depth+1, seen); ok {
				return col, true
			}
		}
	}
	return nil, false
}

func argbColor(v uint32) color.NRGBA {
	return color.NRGBA{
		A: uint8(v >> 24),
		R: uint8(v >> 16),
		G: uint8(v >> 8),
		B: uint8(v),
	}
}

func parseHexColor(s string) (color.NRGBA, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "#")
	switch len(s) {
	case 6:
		v, err := strconv.ParseUint(s, 16, 32)
		if err != nil {
			return color.NRGBA{}, false
		}
		return color.NRGBA{A: 0xff, R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v)}, true
	case 8:
		v, err := strconv.ParseUint(s, 16, 32)
		if err != nil {
			return color.NRGBA{}, false
		}
		return argbColor(uint32(v)), true
	default:
		return color.NRGBA{}, false
	}
}

func (t *arscTable) bestRasterImage(ids []uint32, files map[string]*zip.File) image.Image {
	var bestImg image.Image
	var bestScore int64
	for _, id := range ids {
		seen := map[uint32]bool{}
		for _, p := range t.resolveStrings(id, "", 0, seen) {
			if !isRasterPath(p) {
				continue
			}
			zf := files[p]
			if zf == nil || zf.UncompressedSize64 > 2<<20 {
				continue
			}
			data, err := readZipBytes(zf, 2<<20)
			if err != nil {
				continue
			}
			img, _, err := image.Decode(bytes.NewReader(data))
			if err != nil || img == nil {
				continue
			}
			b := img.Bounds()
			area := int64(b.Dx()) * int64(b.Dy())
			// Ignore tiny 1px / non-square artifacts; pick largest square-ish icon.
			if b.Dx() < 24 || b.Dy() < 24 {
				continue
			}
			score := area + int64(len(data))/1024
			if score > bestScore {
				bestScore = score
				bestImg = img
			}
		}
	}
	return bestImg
}

func compositeAdaptiveIcon(xmlData []byte, tbl *arscTable, files map[string]*zip.File) image.Image {
	if len(xmlData) < 8 {
		return nil
	}
	pos := int(binary.LittleEndian.Uint16(xmlData[2:]))
	var strs []string
	var isAdaptive bool
	var fgRef, bgRef uint32
	var bgCol color.Color

	for pos+8 <= len(xmlData) {
		ct := binary.LittleEndian.Uint16(xmlData[pos:])
		csz := int(binary.LittleEndian.Uint32(xmlData[pos+4:]))
		if csz <= 0 || pos+csz > len(xmlData) {
			break
		}
		if ct == chunkStringPool {
			strs, _ = parseStringPool(xmlData, pos)
		} else if ct == chunkXMLStartTag && csz >= 36 {
			nameIdx := int(binary.LittleEndian.Uint32(xmlData[pos+20:]))
			if nameIdx < 0 || nameIdx >= len(strs) {
				pos += csz
				continue
			}
			tag := strs[nameIdx]
			if tag == "adaptive-icon" {
				isAdaptive = true
			} else if isAdaptive && (tag == "foreground" || tag == "background") {
				attrStart := int(binary.LittleEndian.Uint16(xmlData[pos+24:]))
				attrSize := int(binary.LittleEndian.Uint16(xmlData[pos+26:]))
				attrCnt := int(binary.LittleEndian.Uint16(xmlData[pos+28:]))
				if attrSize < 20 {
					pos += csz
					continue
				}
				for i := 0; i < attrCnt; i++ {
					ap := pos + 16 + attrStart + i*attrSize
					if ap+20 > pos+csz {
						break
					}
					aNameIdx := int(binary.LittleEndian.Uint32(xmlData[ap+4:]))
					aType := xmlData[ap+15]
					aData := binary.LittleEndian.Uint32(xmlData[ap+16:])
					if aNameIdx < 0 || aNameIdx >= len(strs) || strs[aNameIdx] != "drawable" {
						continue
					}
					if tag == "foreground" && aType == resTypeRef {
						fgRef = aData
					} else if tag == "background" {
						if aType == resTypeRef {
							bgRef = aData
						} else if aType >= resTypeColorBeg && aType <= resTypeColorEnd {
							bgCol = argbColor(aData)
						} else if aType == resTypeString && int(aData) < len(strs) {
							if col, ok := parseHexColor(strs[aData]); ok {
								bgCol = col
							}
						}
					}
				}
			}
		}
		pos += csz
	}
	if !isAdaptive || fgRef == 0 {
		return nil
	}
	fg := tbl.bestRasterImage([]uint32{fgRef}, files)
	if fg == nil {
		return nil
	}
	if bgRef != 0 {
		if bg := tbl.bestRasterImage([]uint32{bgRef}, files); bg != nil {
			sz := fg.Bounds().Dx()
			if bg.Bounds().Dx() > sz {
				sz = bg.Bounds().Dx()
			}
			canvas := image.NewNRGBA(image.Rect(0, 0, sz, sz))
			drawScaled(canvas, bg)
			drawScaled(canvas, fg)
			return canvas
		}
		if col, ok := tbl.resolveColor(bgRef, 0, map[uint32]bool{}); ok {
			bgCol = col
		}
	}
	if bgCol == nil {
		return fg
	}
	sz := max(fg.Bounds().Dx(), fg.Bounds().Dy())
	canvas := image.NewNRGBA(image.Rect(0, 0, sz, sz))
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{C: bgCol}, image.Point{}, draw.Src)
	drawScaled(canvas, fg)
	return canvas
}

// drawScaled performs simple nearest-neighbor scaling onto dst (zero deps).
func drawScaled(dst *image.NRGBA, src image.Image) {
	db := dst.Bounds()
	sb := src.Bounds()
	dw, dh := db.Dx(), db.Dy()
	sw, sh := sb.Dx(), sb.Dy()
	if dw <= 0 || dh <= 0 || sw <= 0 || sh <= 0 {
		return
	}
	if sw == dw && sh == dh {
		draw.Draw(dst, db, src, sb.Min, draw.Over)
		return
	}
	scaled := image.NewNRGBA(db)
	for y := 0; y < dh; y++ {
		sy := sb.Min.Y + y*sh/dh
		for x := 0; x < dw; x++ {
			sx := sb.Min.X + x*sw/dw
			scaled.Set(x, y, src.At(sx, sy))
		}
	}
	draw.Draw(dst, db, scaled, db.Min, draw.Over)
}
