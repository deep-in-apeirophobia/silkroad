package server

import (
	"path"
	"strings"
)

// contentTypes maps lowercase file extensions to Content-Type. It is a fixed
// table rather than the mime package so the answer does not depend on
// /etc/mime.types on whatever host runs the binary (the image has none).
var contentTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".htm":  "text/html; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".mjs":  "text/javascript; charset=utf-8",
	".json": "application/json",
	".map":  "application/json",
	".xml":  "application/xml",
	".txt":  "text/plain; charset=utf-8",
	// Markdown and other source as plain text so browsers show it instead
	// of downloading it.
	".md":   "text/plain; charset=utf-8",
	".log":  "text/plain; charset=utf-8",
	".yaml": "text/plain; charset=utf-8",
	".yml":  "text/plain; charset=utf-8",
	".csv":  "text/csv; charset=utf-8",
	".tsv":  "text/tab-separated-values; charset=utf-8",

	".svg":  "image/svg+xml",
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".avif": "image/avif",
	".ico":  "image/x-icon",
	".bmp":  "image/bmp",

	".woff":  "font/woff",
	".woff2": "font/woff2",
	".ttf":   "font/ttf",
	".otf":   "font/otf",

	".mp4":  "video/mp4",
	".webm": "video/webm",
	".mp3":  "audio/mpeg",
	".ogg":  "audio/ogg",
	".wav":  "audio/wav",

	".wasm":        "application/wasm",
	".pdf":         "application/pdf",
	".zip":         "application/zip",
	".gz":          "application/gzip",
	".webmanifest": "application/manifest+json",
}

func contentType(file string) string {
	if ct, ok := contentTypes[strings.ToLower(path.Ext(file))]; ok {
		return ct
	}
	return "application/octet-stream"
}
