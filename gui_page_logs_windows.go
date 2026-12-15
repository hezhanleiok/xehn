//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lxn/walk"
)

// Logs is one card per the approved mock: the page head carries the retention
// line and the three actions (复制 / 导出 / 清空), the card's first row carries the
// four level pills and the keyword box, then the monospace log lines, and the
// card's foot splits the level counts from the log file's path.
//
// The old page had three tabs (运行日志 / 连接记录 / 调试信息) with a different
// action set on each. Two of those were duplicates — "连接记录" is a filter over
// the same lines, and "调试信息" is the copy action plus a different selection —
// so the tab bar became the filter row and everything is now reachable from one
// place. The diagnostic snapshot keeps its own two actions at the end of the
// action group, because "copy the environment block" is not a log operation.
const (
	logRowH   = 26.0
	logPillH  = 26.0
	logFootH  = 30.0
	logHeadRow = 40.0
)

// logLevelIDs are the filter pills, in the mock's order.
var logLevelIDs = []string{"", "info", "warn", "err"}

func logLevelLabel(id string) string {
	switch id {
	case "info":
		return tr("信息")
	case "warn":
		return tr("警告")
	case "err":
		return tr("错误")
	default:
		return tr("全部")
	}
}

// logLines returns the lines the panel should show under the current level and
// keyword filters. Copy and export deliberately do NOT use it.
func (u *natUI) logLines() []natLog {
	all := u.m.logs
	filter := u.m.logFilter
	q := strings.ToLower(strings.TrimSpace(u.m.logQuery))
	if filter == "" && q == "" {
		return all
	}
	if u.m.logRev != 0 && u.m.logFilterRev == u.m.logRev && u.m.logFiltered != nil &&
		u.m.logFilterKey == filter && u.m.logFilterQuery == q {
		return u.m.logFiltered
	}
	out := make([]natLog, 0, len(all))
	for _, l := range all {
		switch filter {
		case "info":
			if l.lv != 0 {
				continue
			}
		case "warn":
			if l.lv != 1 {
				continue
			}
		case "err":
			if l.lv != 2 {
				continue
			}
		}
		if q != "" && !strings.Contains(strings.ToLower(l.text), q) {
			continue
		}
		out = append(out, l)
	}
	if u.m.logRev != 0 {
		u.m.logFilterRev = u.m.logRev
		u.m.logFilterKey = filter
		u.m.logFilterQuery = q
		u.m.logFiltered = out
	}
	return out
}

func clipLogDisplay(s string, maxRunes int) string {
	if len(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i] + "…"
		}
		n++
	}
	return s
}

// paintLogs is the log page. Its geometry comes from one helper so the
// scrollbar, the wheel and the paint pass cannot disagree about the card.
func (u *natUI) paintLogs(c *walk.Canvas) {
	x, y, w := u.contentX(), shellBodyY, u.contentW()
	h := 700 - y - 14
	u.cardPlain(c, x, y, w, h)
	u.paintLogFilterRow(c, x, y, w)
	u.paintRunLog(c, x, y, w, h)
	u.paintLogFoot(c, x, y, w, h)
}

// paintLogHeadActions is the log page's action group in the page head.
func (u *natUI) paintLogHeadActions(c *walk.Canvas, x, w float64) {
	busy := u.subRefreshBusy.Load() && false // placeholder: log actions are never busy
	_ = busy
	acts := []pageHeadAction{
		{"logcopy", tr("复制"), "copy", false, len(u.m.logs) > 0},
		{"logexport", tr("导出"), "download", false, len(u.m.logs) > 0},
		{"logclear", tr("清空"), "trash", false, len(u.m.logs) > 0},
	}
	u.paintHeadActions(c, x, w, acts)
}

// paintLogFilterRow is the card's first band: the four level pills on the left,
// the keyword box on the right. Both are view filters. A pill is a chip; the
// active one is the mock's accentSoft fill with accent text and no border.
func (u *natUI) paintLogFilterRow(c *walk.Canvas, x, y, w float64) {
	ry := y + (logHeadRow-logPillH)/2
	cx := x + 14
	for _, id := range logLevelIDs {
		label := logLevelLabel(id)
		pw := chipWidth(label) - 6
		if pw < 54 {
			pw = 54
		}
		r := u.r(cx, ry, pw, logPillH)
		active := u.m.logFilter == id
		if active {
			u.fillRound(c, th.accentSoft, r, pillRad(logPillH))
		} else {
			u.fillRound(c, th.card, r, pillRad(logPillH))
			u.strokeRound(c, th.line, r, pillRad(logPillH))
		}
		col := th.dim
		if active {
			col = th.accent
		} else if u.m.hover == "logfilter:"+id {
			col = th.text
		}
		u.textC(c, label, u.f.f10, col, r)
		u.addSpot("logfilter:"+id, r, true)
		cx += pw + 8
	}

	// Keyword box, 220 wide per the mock, shrinking on a narrow window so it
	// never runs into the pills.
	const qw = 200.0
	qx := x + w - 14 - qw
	if minX := cx + 12; qx < minX {
		qx = minX
	}
	if qw := x + w - 14 - qx; qw > 90 {
		box := u.r(qx, ry, qw, 28)
		u.fillRound(c, th.input, box, ctrlRadius-1)
		if u.m.hover == "logsearch" || u.m.logQuery != "" {
			u.strokeRound(c, th.accentLine, box, ctrlRadius-1)
		} else {
			u.strokeRound(c, th.line, box, ctrlRadius-1)
		}
		u.icon(c, "search", qx+9, ry+7, 14, th.faint)
		txt := u.m.logQuery
		col := th.text
		if txt == "" {
			txt, col = tr("筛选关键字"), th.faint
		}
		u.txt(c, qx+29, ry, qw-40, 28, txt, u.f.f9, col)
		u.addSpot("logsearch", box, true)
		if u.m.logQuery != "" {
			u.icon(c, "close", qx+qw-22, ry+7, 14, th.dim)
			u.addSpot("logsearch:clear", u.r(qx+qw-28, ry+3, 24, 22), true)
		}
	}
	u.hline(c, x, y+logHeadRow, w, th.line)
}

// paintRunLog is the log body: newest at the bottom, one monospace line per
// entry, the level as a tinted tag in its own column. It follows live output
// until the reader scrolls back, and the scrollbar is draggable.
func (u *natUI) paintRunLog(c *walk.Canvas, x, y, w, h float64) {
	top := y + logHeadRow
	bodyH := h - logHeadRow - logFootH
	// Column grid, from the mock: time 104, tag 62, then the message.
	const timeW, tagW = 78.0, 48.0
	msgX := x + 14 + timeW + tagW
	rows := int((bodyH - 8) / logRowH)
	if rows < 1 {
		rows = 1
	}
	u.m.logVisibleRows = rows

	all := u.logLines()
	maxScroll := len(all) - rows
	if maxScroll < 0 {
		maxScroll = 0
	}
	// logScroll counts lines up from the newest, so 0 keeps following live
	// output; the clamp also handles a resize that fits more rows.
	if u.m.logScroll < 0 {
		u.m.logScroll = 0
	}
	if u.m.logScroll > maxScroll {
		u.m.logScroll = maxScroll
	}
	if len(all) == 0 {
		msg := tr("暂无日志")
		if len(u.m.logs) > 0 {
			msg = tr("没有匹配的日志行")
		}
		u.textC(c, msg, u.f.f10, th.faint, u.r(x+14, top+bodyH/2-12, w-28, 24))
		return
	}
	end := len(all) - u.m.logScroll
	start := end - rows
	if start < 0 {
		start = 0
	}
	ly := top + 4
	for _, l := range all[start:end] {
		tag, pillBg, pillCol := "INFO", th.inset, th.dim
		msgCol := th.text
		switch {
		case l.lv == 2:
			tag, pillBg, pillCol, msgCol = "ERROR", th.badSoft, th.bad, th.bad
		case l.lv == 1:
			tag, pillBg, pillCol, msgCol = "WARN", th.warnSoft, th.warn, th.text
		}
		u.txt(c, x+14, ly, timeW, logRowH, l.at.Format("15:04:05.000"), u.f.fmonoM, th.faint)
		pw := chipWidth(tag) - 8
		if pw < 40 {
			pw = 40
		}
		pill := u.r(x+14+timeW, ly+(logRowH-18)/2, pw, 18)
		u.fillRound(c, pillBg, pill, 4)
		u.textC(c, tag, u.f.f8, pillCol, pill)
		u.txt(c, msgX, ly, x+w-14-msgX, logRowH, clipLogDisplay(l.text, 300), u.f.fmonoM, msgCol)
		ly += logRowH
	}
	u.paintLogScrollbar(c, x, top, w, bodyH)
}

// paintLogFoot is the card's bottom band: the per-level counts on the left, the
// log file's path on the right (the mock shows both, and the path is what a user
// needs when they are asked for the file rather than a copy).
func (u *natUI) paintLogFoot(c *walk.Canvas, x, y, w, h float64) {
	fy := y + h - logFootH
	u.hline(c, x, fy, w, th.line)
	var info, warn, errs int
	if u.m.logRev != 0 && u.m.logCountRev == u.m.logRev {
		info, warn, errs = u.m.logInfoCnt, u.m.logWarnCnt, u.m.logErrCnt
	} else {
		for _, l := range u.m.logs {
			switch l.lv {
			case 2:
				errs++
			case 1:
				warn++
			default:
				info++
			}
		}
		if u.m.logRev != 0 {
			u.m.logCountRev = u.m.logRev
			u.m.logInfoCnt, u.m.logWarnCnt, u.m.logErrCnt = info, warn, errs
		}
	}
	u.txt(c, x+14, fy, 260, logFootH,
		trf("INFO %d · WARN %d · ERROR %d", info, warn, errs), u.f.f8, th.faint)
	if p := logFilePath(); p != "" {
		u.textR(c, p, u.f.f8, th.faint, u.r(x+280, fy, w-294, logFootH))
	}
}

// logFilePath is the on-disk log, shortened for the foot. It is the same file the
// health guard and the core write to, so it is what a user is asked to attach.
func logFilePath() string {
	home, err := appDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "xehn.log")
}

// runLogBox is the run-log body's box in design units. Paint and the scrollbar
// drag handlers both derive their geometry from it so the handle can never
// drift from the card it belongs to.
func (u *natUI) runLogBox() (x, y, w, h float64) {
	x, w = u.contentX(), u.contentW()
	y = shellBodyY + logHeadRow
	h = 700 - shellBodyY - 14 - logHeadRow - logFootH
	return
}

// logScrollbarGeom returns the run-log scrollbar in design units plus the
// largest scroll offset. logScroll counts up from the newest line, so the thumb
// rests at the bottom while following live output and climbs toward the top as
// the reader scrolls back into history.
func (u *natUI) logScrollbarGeom(x, y, w, h float64) (trackX, trackTop, trackH, thumbTop, thumbH float64, maxScroll int) {
	trackX = x + w - 9
	trackTop = y + 4
	trackH = h - 8
	rows := u.m.logVisibleRows
	if rows < 1 {
		rows = 1
	}
	maxScroll = len(u.logLines()) - rows
	if maxScroll < 0 {
		maxScroll = 0
	}
	if maxScroll <= 0 {
		return trackX, trackTop, trackH, 0, 0, 0
	}
	thumbH = trackH * float64(rows) / float64(len(u.logLines()))
	if thumbH < 36 {
		thumbH = 36
	}
	off := float64(maxScroll-u.m.logScroll) / float64(maxScroll)
	thumbTop = trackTop + off*(trackH-thumbH)
	return
}

// paintLogScrollbar is the slim draggable indicator on the card's right margin.
// It only appears when history spills past one screen; the thumb brightens on
// hover and while grabbed so the handle reads as interactive, not decoration.
func (u *natUI) paintLogScrollbar(c *walk.Canvas, x, y, w, h float64) {
	trackX, trackTop, trackH, thumbTop, thumbH, maxScroll := u.logScrollbarGeom(x, y, w, h)
	if maxScroll <= 0 {
		return
	}
	u.fillRound(c, mix(th.line, th.card, 0.45), u.r(trackX, trackTop, 4, trackH), 2)
	thumbCol := mix(th.accent, th.card, 0.28)
	if u.m.hover == "log:scrollbar" || u.logDrag {
		thumbCol = mix(th.accent, th.card, 0.08)
	}
	u.fillRound(c, thumbCol, u.r(trackX, thumbTop, 4, thumbH), 2)
	// A wider grab strip than the 4px thumb so the handle is easy to catch.
	u.addSpot("log:scrollbar", u.r(x+w-14, y+4, 12, h-8), true)
}

// beginLogDrag starts a drag on the run-log scrollbar, same contract as the
// settings one: pressing the handle keeps the pointer's offset inside it,
// pressing the track jumps the handle there first and carries on from there.
func (u *natUI) beginLogDrag(py int) {
	x, y, w, h := u.runLogBox()
	_, _, _, thumbTop, thumbH, maxScroll := u.logScrollbarGeom(x, y, w, h)
	if maxScroll <= 0 {
		return
	}
	yy := u.uy(py) - capH
	if yy >= thumbTop && yy <= thumbTop+thumbH {
		u.logGrabDY = yy - thumbTop
	} else {
		u.logGrabDY = thumbH / 2
	}
	u.logDrag = true
	u.dragLogTo(py)
}

// dragLogTo maps the pointer's position on the track onto logScroll. The thumb
// runs bottom (newest) to top (oldest), so the offset is inverted back into the
// lines-up-from-newest count the reader uses.
func (u *natUI) dragLogTo(py int) {
	x, y, w, h := u.runLogBox()
	_, trackTop, trackH, _, thumbH, maxScroll := u.logScrollbarGeom(x, y, w, h)
	if maxScroll <= 0 {
		return
	}
	yy := u.uy(py) - capH
	top := yy - u.logGrabDY
	if top < trackTop {
		top = trackTop
	}
	if maxTop := trackTop + trackH - thumbH; top > maxTop {
		top = maxTop
	}
	span := trackH - thumbH
	if span <= 0 {
		u.m.logScroll = 0
	} else {
		off := (top - trackTop) / span
		u.m.logScroll = int((1 - off) * float64(maxScroll))
	}
	if u.m.logScroll < 0 {
		u.m.logScroll = 0
	}
	if u.m.logScroll > maxScroll {
		u.m.logScroll = maxScroll
	}
	u.invalidate()
}

// exportLog writes the whole session to a file the user picks. It is the same
// text the copy action puts on the clipboard — filters are a view, never a
// truncation — so a bug report can attach either form.
func (u *natUI) exportLog() {
	text := u.logText()
	if strings.TrimSpace(text) == "" {
		u.addLog(tr("没有可导出的日志"), true)
		return
	}
	dlg := walk.FileDialog{
		Title:          tr("导出日志"),
		Filter:         "日志文件 (*.log;*.txt)|*.log;*.txt|所有文件 (*.*)|*.*",
		InitialDirPath: appDirOrHome(),
		FilePath:       "xehn-" + time.Now().Format("2006-01-02-150405") + ".log",
	}
	accepted, err := dlg.ShowSave(u.mw)
	if err != nil {
		u.addLog(tr("导出失败")+": "+err.Error(), true)
		return
	}
	if !accepted {
		return
	}
	if werr := os.WriteFile(dlg.FilePath, []byte(text), 0o644); werr != nil {
		u.addLog(tr("导出失败")+": "+werr.Error(), true)
		return
	}
	u.addLog(trf("日志已导出：%s", dlg.FilePath), false)
}

// appDirOrHome is the export dialog's starting folder: the app's data directory
// when it resolves, the user's home otherwise, never an empty string.
func appDirOrHome() string {
	if d, err := appDir(); err == nil && d != "" {
		return d
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return ""
}
