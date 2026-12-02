package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// maxDiffBytes bounds each file read for terminal diff output.
const maxDiffBytes = 4 << 20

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
