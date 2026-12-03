package chatbot

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// The icon registry the app uses (ppforge_core's, since the kit moved to its own repo) and iconEmoji
// must hold the same ids. Skipped only when neither the app nor the kit is on this machine.
func TestIconEmojiCoversAppIcons(t *testing.T) {
	path := iconRegistryPath()
	src, err := os.ReadFile(path)
	if path == "" || err != nil {
		t.Skip("ppforge_core's icon registry not found (app repo, pub cache or pp-forge-core)")
	}
	ids := regexp.MustCompile(`(?m)^\s*'([a-z0-9_]+)':`).FindAllStringSubmatch(string(src), -1)
	if len(ids) == 0 {
		t.Fatal("no icon ids found in icon_registry.dart")
	}
	app := map[string]bool{}
	for _, m := range ids {
		app[m[1]] = true
		if _, ok := iconEmoji[m[1]]; !ok {
			t.Errorf("icon %q has no emoji", m[1])
		}
	}
	for id := range iconEmoji {
		if !app[id] {
			t.Errorf("emoji for %q, which the app no longer has", id)
		}
	}
}

// iconRegistryPath — ppforge_core's icon_registry.dart as the app pins it: the app's package_config
// (after pub get), else its pubspec.lock git ref in the pub cache (a release checkout), else a
// pp-forge-core checkout beside the app. "" when none is found.
func iconRegistryPath() string {
	const reg = "lib/src/icons/icon_registry.dart"
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	for _, root := range []string{"../../../..", "../../../../.."} { // main / release checkout, a worktree
		app := filepath.Join(root, "chubi-pocket-app")
		if b, err := os.ReadFile(filepath.Join(app, ".dart_tool", "package_config.json")); err == nil {
			var cfg struct {
				Packages []struct {
					Name    string `json:"name"`
					RootURI string `json:"rootUri"`
				} `json:"packages"`
			}
			if json.Unmarshal(b, &cfg) == nil {
				for _, p := range cfg.Packages {
					if p.Name != "ppforge_core" {
						continue
					}
					dir := p.RootURI
					if u, err := url.Parse(dir); err == nil && u.Scheme == "file" {
						dir = strings.TrimPrefix(u.Path, "/")
						if runtime.GOOS != "windows" {
							dir = "/" + dir
						}
					} else {
						dir = filepath.Join(app, ".dart_tool", dir)
					}
					if p := filepath.Join(dir, reg); exists(p) {
						return p
					}
				}
			}
		}
		if b, err := os.ReadFile(filepath.Join(app, "pubspec.lock")); err == nil {
			if m := regexp.MustCompile(`(?s)ppforge_core:.*?resolved-ref: "?([0-9a-f]{40})`).FindSubmatch(b); m != nil {
				for _, cache := range pubCaches() {
					if p := filepath.Join(cache, "git", "ppforge-core-"+string(m[1]), reg); exists(p) {
						return p
					}
				}
			}
		}
		if p := filepath.Join(root, "pp-forge-core", reg); exists(p) {
			return p
		}
	}
	return ""
}

func pubCaches() []string {
	var out []string
	if c := os.Getenv("PUB_CACHE"); c != "" {
		out = append(out, c)
	}
	if c := os.Getenv("LOCALAPPDATA"); c != "" {
		out = append(out, filepath.Join(c, "Pub", "Cache"))
	}
	if h, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(h, ".pub-cache"))
	}
	return out
}
