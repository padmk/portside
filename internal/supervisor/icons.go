package supervisor

import (
	"os"
	"path/filepath"
	"sync"
	"time"
)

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
}

type iconEntry struct {
	path string
	at   time.Time
}

var iconCache sync.Map // dir+"\x00"+explicit -> iconEntry

// IconPath returns the icon file for a server directory, preferring an
// explicitly configured one. Results are cached for a minute.
func IconPath(dir, explicit string) string {
	key := dir + "\x00" + explicit
	if e, ok := iconCache.Load(key); ok && time.Since(e.(iconEntry).at) < time.Minute {
		return e.(iconEntry).path
	}
	p := findIcon(dir, explicit)
	iconCache.Store(key, iconEntry{p, time.Now()})
	return p
}

func findIcon(dir, explicit string) string {
	if explicit != "" {
		if st, err := os.Stat(explicit); err == nil && !st.IsDir() {
			return explicit
		}
		return ""
	}
	for _, rel := range iconCandidates {
		p := filepath.Join(dir, rel)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Size() < 2<<20 {
			return p
		}
	}
	return ""
}
