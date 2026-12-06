package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// The teal and gold palette.
var (
	teal  = lipgloss.Color("#5fd4c4")
	gold  = lipgloss.Color("#e5c07b")
	red   = lipgloss.Color("#ef6b73")
	title = lipgloss.NewStyle().Bold(true).Foreground(teal)
	faint = lipgloss.NewStyle().Faint(true)
	focus = lipgloss.NewStyle().Foreground(teal)
	mark  = lipgloss.NewStyle().Foreground(gold)
	alert = lipgloss.NewStyle().Foreground(red)
)

// step is one screen. update gets messages the parent does not handle and
// reports when the screen is done. view renders within the available space.
type step interface {
	update(msg tea.Msg) (done bool, cmd tea.Cmd)
	view(width, height int) string
}

// window returns the range of n lines to show so that line cursor is
// visible in height lines.
func window(n, cursor, height int) (int, int) {
	if height <= 0 {
		return 0, 0
	}
	if n <= height {
		return 0, n
	}
	start := min(max(cursor-height/2, 0), n-height)
	return start, start + height
}

func wrapLines(s string, width int) []string {
	return strings.Split(lipgloss.Wrap(s, width, ""), "\n")
}

func screenHeader(heading, help string, width int) []string {
	lines := wrapLines(title.Render(heading), width)
	if help != "" {
		lines = append(lines, wrapLines(faint.Render(help), width)...)
	}
	return lines
}

func newInput() textinput.Model {
	in := textinput.New()
	styles := in.Styles()
	styles.Cursor.Blink = false
	in.SetStyles(styles)
	return in
}

// inputView constrains a copy so rendering at a different width does not
// change the editing state. SetCursor recalculates the visible text offsets.
func inputView(in textinput.Model, width int) string {
	in.SetWidth(max(1, width-lipgloss.Width(in.Prompt)-1))
	in.SetCursor(in.Position())
	return in.View()
}

// option is one entry of a choice; a disabled one says why.
type option struct {
	label, value, disabled string
}

// choice picks one option. With filter set, typing narrows the list.
type choice struct {
	title, help string
	options     []option
	cursor      int
	filter      *textinput.Model
	pick        func(value string)
}

func newChoice(title, help string, options []option, current string, pick func(string)) *choice {
	c := &choice{title: title, help: help, options: options, pick: pick}
	for i, o := range options {
		if o.value == current {
			c.cursor = i
		}
	}
	return c
}

// filtered makes the choice searchable, for long lists.
func (c *choice) filtered() *choice {
	in := newInput()
	in.Prompt = "search: "
	in.Focus()
	c.filter = &in
	return c
}

func (c *choice) visible() []option {
	if c.filter == nil || c.filter.Value() == "" {
		return c.options
	}
	var out []option
	for _, o := range c.options {
		if strings.Contains(strings.ToLower(o.label), strings.ToLower(c.filter.Value())) {
			out = append(out, o)
		}
	}
	return out
}

func (c *choice) update(msg tea.Msg) (bool, tea.Cmd) {
	if key, ok := msg.(tea.KeyPressMsg); ok {
		shown := c.visible()
		switch key.String() {
		case "up", "ctrl+p":
			c.cursor = max(c.cursor-1, 0)
			return false, nil
		case "down", "ctrl+n":
			c.cursor = max(0, min(c.cursor+1, len(shown)-1))
			return false, nil
		case "enter":
			if c.cursor < len(shown) && shown[c.cursor].disabled == "" {
				c.pick(shown[c.cursor].value)
				return true, nil
			}
			return false, nil
		case "k":
			if c.filter == nil {
				c.cursor = max(c.cursor-1, 0)
			}
		case "j":
			if c.filter == nil {
				c.cursor = max(0, min(c.cursor+1, len(shown)-1))
			}
		}
	}
	if c.filter == nil {
		return false, nil
	}
	before := c.filter.Value()
	in, cmd := c.filter.Update(msg)
	c.filter = &in
	if in.Value() != before {
		c.cursor = 0
	}
	return false, cmd
}

func (c *choice) view(width, height int) string {
	header := screenHeader(c.title, c.help, width)
	if c.filter != nil {
		header = append(header, wrapLines(inputView(*c.filter, width), width)...)
	}
	header = append(header, "")
	var lines []string
	cursorLine := 0
	for i, o := range c.visible() {
		line := "  " + o.label
		if i == c.cursor {
			cursorLine = len(lines)
			line = focus.Render("> " + o.label)
		}
		if o.disabled != "" {
			line = faint.Render("  " + o.label + "  (" + o.disabled + ")")
		}
		lines = append(lines, wrapLines(line, width)...)
	}
	if len(lines) == 0 {
		lines = []string{faint.Render("  no match")}
	}
	start, end := window(len(lines), cursorLine, height-len(header))
	return strings.Join(append(header, lines[start:end]...), "\n")
}

// field is one text input of a form.
type field struct {
	label string
	input textinput.Model
}

func newField(label, value string, secret bool) field {
	in := newInput()
	in.SetValue(value)
	if secret {
		in.EchoMode = textinput.EchoPassword
	}
	return field{label: label, input: in}
}

// form edits text fields; submit checks them and stores their values.
// Enter moves to the next field and submits on the last one, or on any
// field once enough says the rest doesn't matter.
type form struct {
	title, help string
	fields      []field
	focus       int
	err         string
	submit      func(values []string) error
	enough      func(values []string) bool
}

func newForm(title, help string, submit func([]string) error, fields ...field) *form {
	f := &form{title: title, help: help, fields: fields, submit: submit}
	f.fields[0].input.Focus()
	return f
}

func (f *form) move(to int) tea.Cmd {
	f.fields[f.focus].input.Blur()
	f.focus = (to + len(f.fields)) % len(f.fields)
	return f.fields[f.focus].input.Focus()
}

func (f *form) update(msg tea.Msg) (bool, tea.Cmd) {
	if key, ok := msg.(tea.KeyPressMsg); ok {
		switch key.String() {
		case "tab", "down":
			return false, f.move(f.focus + 1)
		case "shift+tab", "up":
			return false, f.move(f.focus - 1)
		case "enter":
			values := make([]string, len(f.fields))
			for i, fl := range f.fields {
				v := fl.input.Value()
				if fl.input.EchoMode == textinput.EchoNormal {
					v = strings.TrimSpace(v)
				}
				values[i] = v
			}
			if f.focus < len(f.fields)-1 && (f.enough == nil || !f.enough(values)) {
				return false, f.move(f.focus + 1)
			}
			if err := f.submit(values); err != nil {
				f.err = err.Error()
				return false, nil
			}
			return true, nil
		}
	}
	input := &f.fields[f.focus].input
	if paste, ok := msg.(tea.PasteMsg); ok && input.EchoMode == textinput.EchoPassword {
		// A copied line may include its terminator. Bubbles would turn it
		// into a space, which is hard to spot in a masked field.
		paste.Content = strings.TrimRight(paste.Content, "\r\n")
		msg = paste
	}
	before := input.Value()
	var cmd tea.Cmd
	*input, cmd = input.Update(msg)
	if input.Value() != before {
		f.err = ""
	}
	return false, cmd
}

func (f *form) view(width, height int) string {
	header := append(screenHeader(f.title, f.help, width), "")
	var lines []string
	cursorLine := 0
	for i, fl := range f.fields {
		label := fmt.Sprintf("%-22s", fl.label)
		if i == f.focus {
			cursorLine = len(lines)
			label = focus.Render(label)
		}
		lines = append(lines, wrapLines(label+inputView(fl.input, width-lipgloss.Width(label)), width)...)
	}
	var errorLines []string
	if f.err != "" {
		errorLines = append([]string{""}, wrapLines(alert.Render(f.err), width)...)
	}
	start, end := window(len(lines), cursorLine, height-len(header)-len(errorLines))
	return strings.Join(append(append(header, lines[start:end]...), errorLines...), "\n")
}

// item is one entry of a multi-select. A fixed one follows another choice
// and can't be toggled; note says which.
type item struct {
	label, value, desc, note string
	checked, fixed           bool
}

// section groups items under a heading, such as a module category.
type section struct {
	name  string
	items []item
}

// multi selects any number of items, section by section.
type multi struct {
	title, help string
	sections    []section
	cursor      int
	submit      func(values []string)
}

func (m *multi) at(i int) *item {
	for s := range m.sections {
		if i < len(m.sections[s].items) {
			return &m.sections[s].items[i]
		}
		i -= len(m.sections[s].items)
	}
	return nil
}

func (m *multi) count() int {
	n := 0
	for _, s := range m.sections {
		n += len(s.items)
	}
	return n
}

func (m *multi) update(msg tea.Msg) (bool, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return false, nil
	}
	switch key.String() {
	case "up", "k":
		m.cursor = max(m.cursor-1, 0)
	case "down", "j":
		m.cursor = max(0, min(m.cursor+1, m.count()-1))
	case "space", "x":
		if it := m.at(m.cursor); it != nil && !it.fixed {
			it.checked = !it.checked
		}
	case "enter":
		var values []string
		for _, s := range m.sections {
			for _, it := range s.items {
				if it.checked {
					values = append(values, it.value)
				}
			}
		}
		m.submit(values)
		return true, nil
	}
	return false, nil
}

func (m *multi) view(width, height int) string {
	var lines []string
	cursorLine, n := 0, 0
	for _, s := range m.sections {
		lines = append(lines, wrapLines(mark.Render(s.name), width)...)
		for _, it := range s.items {
			box := "[ ]"
			if it.checked {
				box = "[x]"
			}
			label := it.label
			if it.note != "" {
				label += " (" + it.note + ")"
			}
			line := fmt.Sprintf("  %s %-18s", box, label)
			if n == m.cursor {
				line = focus.Render(fmt.Sprintf("> %s %-18s", box, label))
				cursorLine = len(lines)
			}
			if it.desc != "" {
				line += " " + faint.Render(it.desc)
			}
			lines = append(lines, wrapLines(line, width)...)
			n++
		}
	}
	header := append(screenHeader(m.title, m.help, width), "")
	start, end := window(len(lines), cursorLine, height-len(header))
	return strings.Join(append(header, lines[start:end]...), "\n")
}

// text is a screen to read; enter goes on.
type text struct {
	title, body string
}

func (t *text) update(msg tea.Msg) (bool, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	return ok && key.String() == "enter", nil
}

func (t *text) view(width, _ int) string {
	return lipgloss.Wrap(title.Render(t.title)+"\n\n"+t.body, width, "")
}
