package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The "bypass mainland" preset emits GEOSITE,cn and GEOIP,CN rules, and mihomo
// refuses to start a config that references geodata it does not have. The
// databases are ~13 MB, so they are not embedded in the binary: the release
// ZIP carries them, and an install that lacks them fetches them here.
//
// meta-rules-dat publishes both files under a moving "latest" tag, which is
// what mihomo's own auto-update uses. A size floor alone is not enough to
// accept a download: a geosite.dat truncated a few KB short still passes the
// floor but makes mihomo abort at rule-load time with "invalid wire-format
// data". Every file is therefore parsed by the core before it is accepted.
const (
	geoDataRepo   = "MetaCubeX/meta-rules-dat"
	geoDataTagURL = "https://github.com/" + geoDataRepo + "/releases/download/latest/"
)

// geoAssets are the files mihomo needs, in download order.
var geoAssets = []struct {
	Name string
	Min  int64
}{
	{"geosite.dat", 512 * 1024},
	{"geoip.metadb", 512 * 1024},
}

// geoProbeConfig exercises every category the bypass preset needs. Running the
// core against it is the only honest integrity check: the file format is
// protobuf, and a cut-off tail is invisible to a size check.
const geoProbeConfig = `mixed-port: 0
mode: rule
log-level: silent
ipv6: false
proxies:
  - name: PROBE
    type: socks5
    server: 127.0.0.1
    port: 9
rules:
  - GEOSITE,cn,DIRECT
  - GEOSITE,geolocation-!cn,PROBE
  - GEOIP,CN,DIRECT
  - MATCH,DIRECT
`

// GeoDataNames lists the files GeoDataReady looks for.
func GeoDataNames() []string {
	out := make([]string, 0, len(geoAssets))
	for _, a := range geoAssets {
		out = append(out, a.Name)
	}
	return out
}

// GeoDataReady reports whether every database mihomo needs is on disk and looks
// complete (a 0-byte placeholder left by a failed download does not count).
// This is the cheap check used by the UI; GeoDataValid is the authoritative one.
func GeoDataReady(dir string) bool {
	for _, a := range geoAssets {
		fi, err := os.Stat(filepath.Join(dir, a.Name))
		if err != nil || fi.Size() < a.Min {
			return false
		}
	}
	return true
}

// GeoDataValid asks the core to parse the databases with the same rule shapes
// the bypass preset renders. A truncated geosite.dat fails here even though it
// passed GeoDataReady's size floor.
func GeoDataValid(dir string) error {
	if !GeoDataReady(dir) {
		return errors.New("geo 数据缺失或文件过小")
	}
	bin := filepath.Join(dir, ExeName())
	if _, err := os.Stat(bin); err != nil {
		return fmt.Errorf("内核缺失: %w", err)
	}
	// The probe file lives in the system temp dir: the core dir may be
	// read-only (a machine-wide install), and -f accepts an absolute path.
	probe, err := os.CreateTemp("", "xehn-geo-probe-*.yaml")
	if err != nil {
		return err
	}
	path := probe.Name()
	defer os.Remove(path)
	if _, err := probe.WriteString(geoProbeConfig); err != nil {
		_ = probe.Close()
		return err
	}
	if err := probe.Close(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-t", "-d", dir, "-f", path)
	hideConsole(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 500 {
			msg = msg[len(msg)-500:]
		}
		if msg == "" {
			return fmt.Errorf("内核无法解析 Geo 数据: %w", err)
		}
		return fmt.Errorf("内核无法解析 Geo 数据: %w: %s", err, msg)
	}
	return nil
}

// geoCheck caches the last validation keyed by the size and mtime of every
// input. Rendering a config and painting the settings page both ask whether the
// data is usable; spawning the core on each of those would be wasteful, while a
// stale answer after a re-download would be wrong.
var geoCheck struct {
	mu  sync.Mutex
	key string
	err error
}

func geoCheckKey(dir string) (string, bool) {
	parts := make([]string, 0, len(geoAssets)+1)
	for _, name := range append(GeoDataNames(), ExeName()) {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			return "", false
		}
		parts = append(parts, fmt.Sprintf("%s:%d:%d", name, fi.Size(), fi.ModTime().UnixNano()))
	}
	return strings.Join(parts, "|"), true
}

// GeoDataValidCached is GeoDataValid with a cache keyed on the files it reads.
func GeoDataValidCached(dir string) error {
	key, ok := geoCheckKey(dir)
	if !ok {
		return errors.New("geo 数据或内核缺失")
	}
	geoCheck.mu.Lock()
	defer geoCheck.mu.Unlock()
	if geoCheck.key == key {
		return geoCheck.err
	}
	err := GeoDataValid(dir)
	geoCheck.key, geoCheck.err = key, err
	return err
}

// DownloadGeoData fetches the databases into dir. A present-but-corrupt set is
// re-downloaded rather than trusted: the old implementation skipped any file
// above the size floor, which made a truncated geosite.dat impossible to repair
// from the UI.
// logf receives one line per file, suitable for the GUI log panel.
func DownloadGeoData(ctx context.Context, dir string, logf func(string)) error {
	if logf == nil {
		logf = func(string) {}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Fast path: the set on disk already parses.
	if GeoDataValidCached(dir) == nil {
		return nil
	}
	logf("Geo 数据无法被内核解析，重新下载覆盖…")
	return downloadGeoAssets(ctx, &http.Client{Timeout: 5 * time.Minute}, dir, logf)
}

// downloadGeoAssets fetches every database and validates the set. It is the one
// install path shared by the manual button and the periodic refresh, so the two
// cannot drift on validation.
func downloadGeoAssets(ctx context.Context, client *http.Client, dir string, logf func(string)) error {
	for _, a := range geoAssets {
		dst := filepath.Join(dir, a.Name)
		logf(fmt.Sprintf("下载 %s（%s）…", a.Name, geoDataTagURL+a.Name))
		n, err := fetchToFile(ctx, client, geoDataTagURL+a.Name, dst, a.Min)
		if err != nil {
			return fmt.Errorf("%s: %w", a.Name, err)
		}
		logf(fmt.Sprintf("%s 完成（%.1f MB）", a.Name, float64(n)/(1024*1024)))
	}
	// Validation must run against the files that actually landed. A set the
	// core cannot parse is worse than a stale one, so this is fatal here and
	// the caller reports it instead of starting a session on broken data.
	if err := GeoDataValidCached(dir); err != nil {
		return fmt.Errorf("下载的 Geo 数据仍无法被内核解析: %w", err)
	}
	return nil
}

// fetchToFile streams url into dst through a .part file, so an interrupted
// download never leaves a half-written database where mihomo would read it.
func fetchToFile(ctx context.Context, client *http.Client, url, dst string, min int64) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "xehn")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	tmp := dst + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(tmp)
		return n, copyErr
	}
	if closeErr != nil {
		os.Remove(tmp)
		return n, closeErr
	}
	// A blocked network often answers with a small HTML page and status 200;
	// the size floor is what turns that into a visible failure instead of a
	// database mihomo chokes on at connect time.
	if n < min {
		os.Remove(tmp)
		return n, fmt.Errorf("下载内容异常（只有 %d 字节）", n)
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return n, err
	}
	return n, nil
}
