package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// The geo databases are a *snapshot* of the mainland/foreign split at download
// time. Domains move between the two lists constantly — a CDN gets a new
// hostname, a site moves its API to a different TLD — so a database that is a
// few weeks stale starts routing some foreign hosts DIRECT and some mainland
// hosts through the tunnel. The cost of that is silent: nothing fails, the split
// is simply slightly wrong, which is why it needs to refresh on its own rather
// than only when the user happens to re-download.
//
// Design constraints, each learned from the failure it prevents:
//
//   - Never clobber a manual update. The user can press 更新规则 at any time; an
//     automatic check that lands a minute later must not overwrite the result
//     with an older copy, and it must not run while a manual download is in
//     flight. geoAutoState records what was last *installed*, so "already have
//     this exact remote revision" is answered without touching the files.
//
//   - Never download to find out. The assets are ~13 MB. A HEAD request carries
//     ETag + Last-Modified, so the common case (nothing changed) costs two
//     headers and no user-visible time.
//
//   - Never break a working install. A refresh that fails validation must leave
//     the previous databases in place. fetchToFile already writes through a
//     .part file, and the validation step runs against what actually landed.
const (
	// GeoAutoCheckInterval is how often the client asks whether the published
	// ruleset changed. Two to three days: the lists change continuously but not
	// fast enough for anything to break within a day, and a longer window keeps
	// the check off the user's connect path.
	GeoAutoCheckInterval = 60 * time.Hour

	// geoAutoStateName records the remote revision that is currently installed.
	geoAutoStateName = "geo-auto.json"

	// geoHeadTimeout bounds one validator round-trip. It runs in the background
	// and must never hold anything up, so a slow or blocked GitHub costs at most
	// this and then the check simply happens next time.
	geoHeadTimeout = 25 * time.Second
)

// geoRemoteRev identifies one published revision of the whole set. A single
// value for both files is enough: they are uploaded together, and a per-file
// compare would only matter if a download were interrupted between the two —
// in which case the state file was never written and the next run retries.
type geoRemoteRev struct {
	ETag         string `json:"etag"`
	LastModified string `json:"last_modified"`
	// CheckedAt is when this revision was written into geo-auto.json; it is what
	// GeoAutoCheckDue reads, so the interval survives a restart.
	CheckedAt time.Time `json:"checked_at"`
	// Version is the size of the bytes installed. It answers "did the file
	// actually change on disk" without trusting a truncated write.
	Version map[string]int64 `json:"version"`
}

func (r geoRemoteRev) empty() bool { return r.ETag == "" && r.LastModified == "" }

// GeoAutoCheckDue reports whether the periodic check should run now.
//
// A missing or unreadable state file counts as due: the first launch after an
// upgrade has never checked, and the answer there is "yes, check once", not
// "wait two days". That is also what makes the feature reach an existing
// install without a migration.
func GeoAutoCheckDue(dir string) bool {
	rev, err := loadGeoAutoState(dir)
	if err != nil || rev.CheckedAt.IsZero() {
		return true
	}
	return time.Since(rev.CheckedAt) >= GeoAutoCheckInterval
}

func loadGeoAutoState(dir string) (geoRemoteRev, error) {
	var rev geoRemoteRev
	raw, err := os.ReadFile(filepath.Join(dir, geoAutoStateName))
	if err != nil {
		return rev, err
	}
	if err := json.Unmarshal(raw, &rev); err != nil {
		return rev, err
	}
	return rev, nil
}

func saveGeoAutoState(dir string, rev geoRemoteRev) error {
	raw, err := json.MarshalIndent(rev, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, geoAutoStateName), raw, 0o600)
}

// geoRemoteRevision asks the publisher which revision is current, without
// downloading anything.
//
// Both validator headers are sent back because either can be missing: a CDN
// edge may drop Last-Modified, and the redirect from /releases/download/latest
// is not cacheable, so the answer is per-request rather than per-replica.
func geoRemoteRevision(ctx context.Context, client *http.Client, asset string) (geoRemoteRev, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, geoDataTagURL+asset, nil)
	if err != nil {
		return geoRemoteRev{}, err
	}
	req.Header.Set("User-Agent", "xehn")
	resp, err := client.Do(req)
	if err != nil {
		return geoRemoteRev{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return geoRemoteRev{}, fmt.Errorf("HEAD %s: HTTP %d", asset, resp.StatusCode)
	}
	return geoRemoteRev{
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
	}, nil
}

// geoSetVersion describes the files currently on disk, for the state file.
func geoSetVersion(dir string) map[string]int64 {
	out := make(map[string]int64, len(geoAssets))
	for _, a := range geoAssets {
		if fi, err := os.Stat(filepath.Join(dir, a.Name)); err == nil {
			out[a.Name] = fi.Size()
		}
	}
	return out
}

// EnsureGeoDataFresh is the periodic entry point: it checks the published
// revision and re-downloads only when it differs from what is installed.
//
// It is safe to call on every launch and from a timer. Every early return is a
// no-op that leaves the working install untouched — a failed check, an
// unchanged remote, or a download that does not validate all end with the files
// exactly as they were. logf receives one line per decision so a user who
// wonders why "nothing happened" can see that it was checked and found current.
//
// forced skips the revision compare and re-downloads unconditionally. The
// manual 更新规则 button uses that, but it is also honoured here so both paths
// share the install-and-record sequence.
//
// changed reports whether the files on disk were actually replaced. The caller
// needs it for one decision — a refreshed ruleset only reaches a running session
// on reconnect — and returning it is better than inferring it from log text.
func EnsureGeoDataFresh(ctx context.Context, dir string, forced bool, logf func(string)) (changed bool, err error) {
	if logf == nil {
		logf = func(string) {}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	client := &http.Client{Timeout: 5 * time.Minute}

	if !forced {
		headCtx, cancel := context.WithTimeout(ctx, geoHeadTimeout)
		remote, herr := geoRemoteRevision(headCtx, client, geoAssets[0].Name)
		cancel()
		if herr != nil {
			// A blocked GitHub is the normal state on some networks. Leave the
			// databases alone and try again next interval — do NOT treat this as
			// "rules are broken", which is what an error return here would do if
			// the caller acted on it.
			logf(fmt.Sprintf("规则自动更新：检查失败（%v），保留现有数据", herr))
			return false, nil
		}
		if remote.empty() {
			logf("规则自动更新：发布端未提供版本标识，跳过本次检查")
			return false, nil
		}
		installed, _ := loadGeoAutoState(dir)
		if installed.ETag == remote.ETag && installed.LastModified == remote.LastModified &&
			installed.ETag != "" && len(installed.Version) == len(geoAssets) {
			logf(fmt.Sprintf("规则自动更新：已是最新（%s），无需下载", remote.LastModified))
			if err := saveGeoAutoState(dir, geoRemoteRev{
				ETag: remote.ETag, LastModified: remote.LastModified,
				CheckedAt: time.Now(), Version: installed.Version,
			}); err != nil {
				return false, err
			}
			return false, nil
		}
		// Never let an automatic refresh be the thing that breaks a working
		// install. The user's split works right now; a download that lands a
		// truncated set would replace it with something mihomo refuses to load.
		// So the current set must still validate before it may be overwritten —
		// if it does not, that is a repair, and repairs stay manual (the UI
		// already offers 更新规则 for it) rather than happening behind a running
		// session.
		if GeoDataValidCached(dir) != nil {
			logf("规则自动更新：现有数据未通过校验，交由手动更新处理，本次不替换")
			return false, nil
		}
		// A newer revision is published.
		if err := downloadGeoAssets(ctx, client, dir, logf); err != nil {
			return false, err
		}
		return true, saveGeoAutoState(dir, geoRemoteRev{
			ETag: remote.ETag, LastModified: remote.LastModified,
			CheckedAt: time.Now(), Version: geoSetVersion(dir),
		})
	}

	if err := downloadGeoAssets(ctx, client, dir, logf); err != nil {
		return false, err
	}
	// The forced path has no HEAD to copy, so record what is installed and let
	// the next automatic check discover the revision from the publisher.
	installed, _ := loadGeoAutoState(dir)
	installed.CheckedAt = time.Now()
	installed.Version = geoSetVersion(dir)
	return true, saveGeoAutoState(dir, installed)
}
