package cli

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/grunclepug/arcus/internal/plan"
)

// maxDiffBytes bounds each file read for terminal diff output.
const maxDiffBytes = 4 << 20

const (
	maxJSONDiffFile  = 16 << 10 // 16 KiB per file in JSON plan diffs
	maxJSONDiffTotal = 64 << 10 // 64 KiB total diff text in JSON output
)

// DiffEntry is one changed copied file entry in JSON plan output.
type DiffEntry struct {
	Path   string `json:"path"`
	Status string `json:"status"` // diff | omitted_private | omitted_binary | truncated | unavailable
	Diff   string `json:"diff,omitempty"`
}

// collectPlanDiffs computes secret-safe, size-capped diffs for changed copied
// files in Restack steps. Both the deployed file and its module source are
// inspected on their open file descriptors; files without the world-read bit
// (0o004) are never included so private /etc secrets cannot leak into JSON.
func (a *app) collectPlanDiffs(steps []plan.Step) []DiffEntry {
	var diffs []DiffEntry
	total := 0
	for _, s := range steps {
		if s.Op != plan.Restack {
			continue
		}
		h := a.userHalf()
		if s.Stage.Root() {
			h = a.systemHalf()
		}
		for _, c := range s.Changes {
			if !strings.HasPrefix(c, "~ ") {
				continue
			}
			hostPath := c[2:]
			entry := a.jsonDiffFor(h, hostPath, &total)
			diffs = append(diffs, entry)
		}
	}
	return diffs
}

func (a *app) jsonDiffFor(h *half, hostPath string, total *int) DiffEntry {
	st, err := h.loadState()
	if err != nil {
		return DiffEntry{Path: hostPath, Status: "unavailable"}
	}
	topIdx := -1
	var topSrc string
	for i := len(st.Modules) - 1; i >= 0; i-- {
		l, err := h.layer.LoadLedger(st.Modules[i])
		if err != nil || l == nil {
			continue
		}
		for _, e := range l.Entries {
			if e.Host == hostPath {
				topIdx = i
				topSrc = e.Src
				break
			}
		}
		if topIdx >= 0 {
			break
		}
	}
	if topIdx < 0 {
		return DiffEntry{Path: hostPath, Status: "unavailable"}
	}

	// Verify the topmost layer owning hostPath on disk is actually the stale layer.
	// If only a shadowed lower layer changed, hostPath on disk holds the unchanged upper
	// layer's bytes, so diffing hostPath vs topSrc would produce a misleading empty diff.
	topStale := false
	if stale, err := h.layer.Stale(st.Modules[topIdx]); err == nil {
		for _, c := range stale {
			if c.Op == '~' && c.Host == hostPath {
				topStale = true
				break
			}
		}
	}
	if !topStale {
		// Still report omitted_private if the changed lower layer's source is private.
		for i := topIdx - 1; i >= 0; i-- {
			l, err := h.layer.LoadLedger(st.Modules[i])
			if err != nil || l == nil {
				continue
			}
			for _, e := range l.Entries {
				if e.Host != hostPath {
					continue
				}
				if _, st := readJSONDiffFile(e.Src); st == "omitted_private" {
					return DiffEntry{Path: hostPath, Status: "omitted_private"}
				}
			}
		}
		return DiffEntry{Path: hostPath, Status: "unavailable"}
	}

	oldData, oldStatus := readJSONDiffFile(hostPath)
	if oldStatus != "" {
		return DiffEntry{Path: hostPath, Status: oldStatus}
	}
	curData, curStatus := readJSONDiffFile(topSrc)
	if curStatus != "" {
		return DiffEntry{Path: hostPath, Status: curStatus}
	}
	lines := lineDiff(string(oldData), string(curData))
	if len(lines) == 1 && lines[0] == "(too large to show a diff)" {
		return DiffEntry{Path: hostPath, Status: "truncated"}
	}
	text := strings.Join(lines, "\n")
	if len(text) > maxJSONDiffFile || *total+len(text) > maxJSONDiffTotal {
		return DiffEntry{Path: hostPath, Status: "truncated"}
	}
	*total += len(text)
	return DiffEntry{Path: hostPath, Status: "diff", Diff: text}
}

func readJSONDiffFile(path string) (data []byte, status string) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, "unavailable"
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, "unavailable"
	}
	if info.Mode().Perm()&0o004 == 0 {
		return nil, "omitted_private"
	}
	data, err = io.ReadAll(io.LimitReader(f, maxJSONDiffFile+1))
	if err != nil {
		return nil, "unavailable"
	}
	if len(data) > maxJSONDiffFile {
		return nil, "truncated"
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return nil, "omitted_binary"
	}
	return data, ""
}

// printDiff shows how a deployed copied file differs from its changed source,
// when the changed entry is the one live at that path.
func (a *app) printDiff(h *half, hostPath string) {
	st, err := h.loadState()
	if err != nil {
		return
	}
	for i := len(st.Modules) - 1; i >= 0; i-- {
		l, err := h.layer.LoadLedger(st.Modules[i])
		if err != nil || l == nil {
			continue
		}
		for _, e := range l.Entries {
			if e.Host != hostPath {
				continue
			}
			old, oldLarge, err1 := readDiffFile(hostPath)
			cur, curLarge, err2 := readDiffFile(e.Src)
			if err1 != nil || err2 != nil {
				return
			}
			if oldLarge || curLarge {
				fmt.Fprintln(a.stdout, "          (too large to show a diff)")
				return
			}
			for _, line := range lineDiff(string(old), string(cur)) {
				fmt.Fprintf(a.stdout, "          %s\n", sanitizeTerminal(line))
			}
			return
		}
	}
}

func readDiffFile(path string) (data []byte, tooLarge bool, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s: not a regular file", path)
	}
	data, err = io.ReadAll(io.LimitReader(f, maxDiffBytes+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > maxDiffBytes {
		return nil, true, nil
	}
	return data, false, nil
}

// sanitizeTerminal escapes non-printable runes (C0, DEL, C1, bidi controls,
// zero-width characters) and invalid UTF-8 bytes so untrusted filenames or
// file contents cannot inject terminal control sequences before confirmation.
// Tabs are preserved; newlines are escaped so single-line entries cannot forge
// extra output lines.
func sanitizeTerminal(s string) string {
	clean := utf8.ValidString(s)
	if clean {
		for _, r := range s {
			if r != '\t' && !unicode.IsPrint(r) {
				clean = false
				break
			}
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, "\\x%02x", s[i])
			i++
			continue
		}
		if r == '\t' || unicode.IsPrint(r) {
			b.WriteRune(r)
		} else if r < 0x100 {
			fmt.Fprintf(&b, "\\x%02x", r)
		} else if r <= 0xffff {
			fmt.Fprintf(&b, "\\u%04x", r)
		} else {
			fmt.Fprintf(&b, "\\U%08x", r)
		}
		i += size
	}
	return b.String()
}

// sanitizeLines applies sanitizeTerminal to each line of a multi-line string.
func sanitizeLines(s string) string {
	if !strings.Contains(s, "\n") {
		return sanitizeTerminal(s)
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = sanitizeTerminal(line)
	}
	return strings.Join(lines, "\n")
}

// maxDiffCells bounds the LCS table; config files are far below it.
const maxDiffCells = 4_000_000

// lineDiff returns the removed ("-") and added ("+") lines between a and b,
// in order and removals first, using a longest-common-subsequence table.
func lineDiff(a, b string) []string {
	x, y := strings.Split(a, "\n"), strings.Split(b, "\n")
	if len(x)*len(y) > maxDiffCells {
		return []string{"(too large to show a diff)"}
	}
	// lcs[i][j] is the LCS length of x[i:] and y[j:].
	lcs := make([][]int, len(x)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(y)+1)
	}
	for i := len(x) - 1; i >= 0; i-- {
		for j := len(y) - 1; j >= 0; j-- {
			if x[i] == y[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}

	var out []string
	i, j := 0, 0
	for i < len(x) || j < len(y) {
		switch {
		case i < len(x) && j < len(y) && x[i] == y[j]:
			i, j = i+1, j+1
		case i < len(x) && (j == len(y) || lcs[i+1][j] >= lcs[i][j+1]):
			out = append(out, "- "+x[i])
			i++
		default:
			out = append(out, "+ "+y[j])
			j++
		}
	}
	return out
}
