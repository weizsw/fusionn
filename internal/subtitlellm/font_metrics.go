package subtitlellm

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

var (
	fontCacheMu  sync.RWMutex
	fontCache    = make(map[string]*sfnt.Font)
	fontNotFound = make(map[string]bool)

	// Mock or override hook for deterministic testing.
	fontWidthMeasurerOverride func(text string, fontName string, fontSize float64, scaleX int, spacing float64, bold bool) (float64, bool)
)

// MeasureTextWidth estimates text advance width using sfnt glyph advances for the
// specified font, size, horizontal scale, spacing and bold weight. If the font
// cannot be found or verified, it returns (0, false) so callers safely fall back.
func MeasureTextWidth(text, fontName string, fontSize float64, scaleX int, spacing float64, bold bool, fontsDir string) (float64, bool) {
	if fontWidthMeasurerOverride != nil {
		return fontWidthMeasurerOverride(text, fontName, fontSize, scaleX, spacing, bold)
	}
	if strings.TrimSpace(text) == "" {
		return 0, true
	}
	f := findFont(fontName, bold, fontsDir)
	if f == nil {
		return 0, false
	}
	var b sfnt.Buffer
	var totalAdvance float64
	for _, r := range text {
		glyphIndex, err := f.GlyphIndex(&b, r)
		if err != nil || glyphIndex == 0 {
			// If a glyph is missing from the font, metrics are incomplete.
			// Return false to safely fallback rather than guessing.
			return 0, false
		}
		adv, err := f.GlyphAdvance(&b, glyphIndex, fixed.I(int(math.Round(fontSize))), font.HintingNone)
		if err != nil {
			return 0, false
		}
		totalAdvance += float64(adv) / 64.0
	}
	if scaleX <= 0 {
		scaleX = 100
	}
	width := totalAdvance * (float64(scaleX) / 100.0)
	runes := []rune(text)
	if len(runes) > 1 && spacing != 0 {
		width += float64(len(runes)-1) * spacing
	}
	return width, true
}

func normalizeFontName(name string) string {
	s := strings.ToLower(name)
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "_", "")
	return s
}

func findFont(fontName string, bold bool, fontsDir string) *sfnt.Font {
	normalized := normalizeFontName(fontName)
	if normalized == "" {
		return nil
	}
	// The cache key must include the search directory: a face missing from one
	// font directory must not poison lookups against another directory.
	cacheKey := normalized
	if bold {
		cacheKey += ":bold"
	}
	cacheKey += "|" + fontsDir

	fontCacheMu.RLock()
	if f, ok := fontCache[cacheKey]; ok {
		fontCacheMu.RUnlock()
		return f
	}
	if fontNotFound[cacheKey] {
		fontCacheMu.RUnlock()
		return nil
	}
	fontCacheMu.RUnlock()

	fontCacheMu.Lock()
	defer fontCacheMu.Unlock()

	// Double check after lock
	if f, ok := fontCache[cacheKey]; ok {
		return f
	}
	if fontNotFound[cacheKey] {
		return nil
	}

	var dirs []string
	if fontsDir != "" {
		dirs = append(dirs, fontsDir)
	}
	// Common system font paths across macOS and Linux
	dirs = append(dirs,
		"/Library/Fonts",
		"/System/Library/Fonts",
		"/System/Library/Fonts/Supplemental",
		"/usr/share/fonts",
		"/usr/local/share/fonts",
		"/data/fonts",
		"/app/fonts",
	)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs,
			filepath.Join(home, "Library", "Fonts"),
			filepath.Join(home, ".fonts"),
			filepath.Join(home, ".local", "share", "fonts"),
		)
	}

	likely, rest := collectFontFiles(dirs, normalized)
	for _, group := range [][]string{likely, rest} {
		for _, path := range group {
			if parsed := matchFontFile(path, normalized, bold); parsed != nil {
				fontCache[cacheKey] = parsed
				return parsed
			}
		}
	}

	fontNotFound[cacheKey] = true
	return nil
}

// collectFontFiles walks dirs (metadata only) and partitions font files into
// filename-hinted candidates first, followed by the remaining files in walk order.
func collectFontFiles(dirs []string, normalized string) (likely, rest []string) {
	for _, dir := range dirs {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			continue
		}
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d == nil || d.IsDir() {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(path))
			if ext != ".ttf" && ext != ".otf" && ext != ".ttc" {
				return nil
			}
			base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
			normBase := normalizeFontName(base)
			if normBase != "" && (strings.Contains(normBase, normalized) || strings.Contains(normalized, normBase)) {
				likely = append(likely, path)
			} else {
				rest = append(rest, path)
			}
			return nil
		})
	}
	return likely, rest
}

func matchFontFile(path, normalized string, bold bool) *sfnt.Font {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	if strings.ToLower(filepath.Ext(path)) == ".ttc" {
		coll, err := sfnt.ParseCollection(data)
		if err != nil {
			return nil
		}
		for i := 0; i < coll.NumFonts(); i++ {
			parsed, err := coll.Font(i)
			if err == nil && fontMatches(parsed, normalized, bold) {
				return parsed
			}
		}
		return nil
	}
	parsed, err := sfnt.Parse(data)
	if err == nil && fontMatches(parsed, normalized, bold) {
		return parsed
	}
	return nil
}

func fontMatches(f *sfnt.Font, normalizedTarget string, bold bool) bool {
	var b sfnt.Buffer
	match := false
	for _, id := range []sfnt.NameID{sfnt.NameIDFamily, sfnt.NameIDTypographicFamily, sfnt.NameIDFull} {
		name, err := f.Name(&b, id)
		if err == nil && normalizeFontName(name) == normalizedTarget {
			match = true
			break
		}
	}
	if !match {
		return false
	}
	subfamily, err := f.Name(&b, sfnt.NameIDSubfamily)
	if err == nil {
		normSub := strings.ToLower(subfamily)
		isFaceBold := strings.Contains(normSub, "bold")
		isFaceItalic := strings.Contains(normSub, "italic") || strings.Contains(normSub, "oblique")
		if isFaceItalic {
			return false
		}
		if bold && !isFaceBold {
			return false
		}
		if !bold && isFaceBold {
			return false
		}
	}
	return true
}
