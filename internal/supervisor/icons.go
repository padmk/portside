package supervisor

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const maxIconSize = 2 << 20

// iconTypes are the image formats served as project icons, by lowercase extension.
var iconTypes = map[string]string{
	".svg": "image/svg+xml", ".png": "image/png", ".ico": "image/x-icon",
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".gif": "image/gif",
}

// iconCandidates are common locations of a project's favicon or logo.
var iconCandidates = []string{
	"public/favicon.svg", "public/icon.svg", "public/logo.svg",
	"public/favicon.png", "public/icon.png", "public/apple-touch-icon.png",
	"public/favicon.ico",
	"public/icons/favicon.svg", "public/icons/favicon-32.png", "public/icons/icon-192.png",
	"app/icon.svg", "app/icon.png", "app/favicon.ico",
	"src/app/icon.svg", "src/app/icon.png", "src/app/favicon.ico",
	"static/favicon.svg", "static/favicon.png", "static/favicon.ico",
	"src/assets/logo.svg", "src/assets/images/logo.png",
	"apps/web/public/favicon.svg", "apps/web/public/favicon.ico",
	"apps/web/src/app/icon.svg", "apps/web/app/favicon.ico",
	"web/public/favicon.svg", "web/public/favicon.ico",
	"frontend/public/favicon.svg", "frontend/public/favicon.ico",
	"favicon.svg", "favicon.png", "favicon.ico",
}

type iconEntry struct {
	path string
	at   time.Time
}

var iconCache sync.Map // dir+"\x00"+explicit -> iconEntry

// iconPath returns the icon file for a server directory, preferring an
// explicitly configured one. Results are cached for a minute.
func iconPath(dir, explicit string) string {
	key := dir + "\x00" + explicit
	if e, ok := iconCache.Load(key); ok && time.Since(e.(iconEntry).at) < time.Minute {
		return e.(iconEntry).path
	}
	p := findIcon(dir, explicit)
	iconCache.Store(key, iconEntry{p, time.Now()})
	return p
}

func findIcon(dir, explicit string) string {
	usable := func(path string) bool {
		st, err := os.Stat(path)
		return err == nil && validIcon(st)
	}
	if explicit != "" {
		if iconType(explicit) != "" && usable(explicit) {
			return explicit
		}
		return ""
	}
	for _, rel := range iconCandidates {
		if path := filepath.Join(dir, rel); usable(path) {
			return path
		}
	}
	return ""
}

func iconType(path string) string {
	return iconTypes[strings.ToLower(filepath.Ext(path))]
}

func validIcon(st os.FileInfo) bool {
	return st.Mode().IsRegular() && st.Size() > 0 && st.Size() <= maxIconSize
}

// ReadIcon checks the opened file because the cached path can change under
// us. A pipe must not block Open, and a growing file must not defeat the cap.
func ReadIcon(dir, explicit string) ([]byte, string, error) {
	path := iconPath(dir, explicit)
	kind := iconType(path)
	if kind == "" {
		return nil, "", os.ErrNotExist
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	if !validIcon(st) {
		return nil, "", os.ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(f, maxIconSize+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) == 0 || len(data) > maxIconSize {
		return nil, "", os.ErrInvalid
	}
	return data, kind, nil
}
