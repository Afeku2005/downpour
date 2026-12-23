package main

import (
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

var categoryExts = map[string]string{
	"Video":      "mp4 mkv avi mov wmv flv webm m4v mpg mpeg 3gp ts vob ogv srt",
	"Music":      "mp3 m4a flac wav aac ogg opus wma aiff mid",
	"Documents":  "pdf doc docx xls xlsx ppt pptx txt csv epub mobi rtf odt ods odp md",
	"Compressed": "zip rar 7z tar gz bz2 xz tgz zst iso img",
	"Programs":   "exe msi apk dmg pkg deb rpm appimage jar msix bat",
	"Pictures":   "jpg jpeg png gif webp bmp svg tif tiff heic avif",
}

func categoryFor(name string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	if ext != "" {
		for cat, list := range categoryExts {
			for _, e := range strings.Fields(list) {
				if e == ext {
					return cat
				}
			}
		}
	}
	return "Other"
}

// Kept here instead of using mime.ExtensionsByType, whose answers depend on
// what is installed on the computer.
var typeExts = map[string]string{
	"video/mp4": ".mp4", "video/x-matroska": ".mkv", "video/webm": ".webm", "video/x-msvideo": ".avi",
	"video/quicktime": ".mov", "video/mpeg": ".mpg", "video/x-flv": ".flv", "video/3gpp": ".3gp",
	"audio/mpeg": ".mp3", "audio/mp4": ".m4a", "audio/x-m4a": ".m4a", "audio/flac": ".flac",
	"audio/wav": ".wav", "audio/ogg": ".ogg", "audio/aac": ".aac",
	"application/pdf": ".pdf", "application/zip": ".zip", "application/x-zip-compressed": ".zip",
	"application/vnd.rar": ".rar", "application/x-rar-compressed": ".rar", "application/x-7z-compressed": ".7z",
	"application/gzip": ".gz", "application/x-iso9660-image": ".iso",
	"application/vnd.android.package-archive": ".apk", "application/x-msdownload": ".exe",
	"application/epub+zip": ".epub", "text/plain": ".txt", "text/csv": ".csv", "text/html": ".html",
	"application/json": ".json", "image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif", "image/webp": ".webp",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   ".docx",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         ".xlsx",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx",
}

var (
	scriptExts  = map[string]bool{".php": true, ".asp": true, ".aspx": true, ".jsp": true, ".cgi": true, ".do": true, ".ashx": true}
	rawFilename = regexp.MustCompile(`(?i)filename\s*=\s*"?([^";]+)"?`)
	looksLikeEx = regexp.MustCompile(`^\.[A-Za-z0-9]{1,8}$`)
	reserved    = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\.|$)`)
)

func mediaType(h http.Header) string {
	t, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	return strings.ToLower(strings.TrimSpace(t))
}

func dispositionName(h http.Header) string {
	cd := h.Get("Content-Disposition")
	if cd == "" {
		return ""
	}
	if _, params, err := mime.ParseMediaType(cd); err == nil && params["filename"] != "" {
		return params["filename"]
	}
	if m := rawFilename.FindStringSubmatch(cd); m != nil {
		return m[1]
	}
	return ""
}

func nameFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "download"
	}
	return cleanName(path.Base(u.Path))
}

// pickName decides the file name: what the user asked for, then what the
// server says, then the link itself.
func pickName(wanted string, h http.Header, finalURL string) string {
	name, trusted := wanted, wanted != ""
	if name == "" {
		name = dispositionName(h)
		trusted = name != ""
	}
	if name == "" {
		name = nameFromURL(finalURL)
	}
	name = cleanName(name)
	ext := strings.ToLower(filepath.Ext(name))
	want := typeExts[mediaType(h)]
	if want == "" && wanted != "" {
		// The user typed a name without an extension: take it from the link.
		if e := filepath.Ext(nameFromURL(finalURL)); looksLikeEx.MatchString(e) && !scriptExts[strings.ToLower(e)] {
			want = e
		}
	}
	switch {
	case want == "":
	case scriptExts[ext] && !trusted:
		name = strings.TrimSuffix(name, filepath.Ext(name)) + want
	case !looksLikeEx.MatchString(ext), wanted != "" && categoryFor(name) == "Other" && ext != strings.ToLower(want):
		name = cleanName(name + want)
	}
	return name
}

// cleanName makes a name safe on Windows, Mac and Linux. Names come from
// servers, so this also keeps a file from escaping its folder.
func cleanName(name string) string {
	name = strings.ToValidUTF8(name, "_")
	name = strings.Map(func(r rune) rune {
		switch {
		case strings.ContainsRune(`<>:"/\|?*`, r):
			return '_'
		case r < 32, r == 127, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return -1 // control characters, and marks that disguise an extension
		}
		return r
	}, name)
	name = strings.TrimLeft(strings.TrimRight(name, ". "), " .")
	if name == "" || name == "_" {
		return "download"
	}
	if reserved.MatchString(name) {
		name = "_" + name
	}
	const max = 180
	if len(name) > max {
		ext := filepath.Ext(name)
		if len(ext) > 12 {
			ext = ""
		}
		base := name[:max-len(ext)]
		for !utf8.ValidString(base) {
			base = base[:len(base)-1]
		}
		name = strings.TrimRight(base, ". ") + ext
	}
	return name
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// freeName adds (1), (2)... until neither the file nor its .part exists.
func freeName(dir, name string) string {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 0; ; i++ {
		n := name
		if i > 0 {
			n = fmt.Sprintf("%s (%d)%s", base, i, ext)
		}
		if p := filepath.Join(dir, n); !exists(p) && !exists(p+".part") {
			return n
		}
	}
}
