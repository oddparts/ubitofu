// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 James Braid

package edit

import (
	"bytes"
	"cmp"
	"slices"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
)

// patch replaces source[start:end] with text.
type patch struct {
	start, end int
	text       string
}

// file is one file and the changes to it, all in offsets of source.
type file struct {
	name      string
	source    []byte
	body      *hclsyntax.Body // nil for JSON and new files
	tokens    hclsyntax.Tokens
	patches   []patch // sorted and disjoint
	appended  []byte
	eol       string
	formatted bool
}

func newFile(name string, source []byte, body *hclsyntax.Body) *file {
	f := &file{name: name, source: source, body: body, eol: "\n"}
	if bytes.Contains(source, []byte("\r\n")) {
		f.eol = "\r\n"
	}
	if body != nil {
		f.tokens, _ = hclsyntax.LexConfig(source, name, hcl.InitialPos) // it parsed
	}
	f.formatted = source == nil || body != nil && bytes.Equal(hclwrite.Format(source), source)
	return f
}

// merge adds patches to a sorted set. Deletions may overlap; nothing else may.
func merge(old, add []patch) ([]patch, bool) {
	all := slices.Concat(old, add)
	slices.SortStableFunc(all, func(a, b patch) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
	})
	out := all[:0]
	for _, p := range all {
		n := len(out)
		switch {
		case n > 0 && p == out[n-1] && (p.text == "," || p.text == ""):
		case n > 0 && p.start < out[n-1].end:
			if p.text != "" || out[n-1].text != "" {
				return nil, false
			}
			out[n-1].end = max(out[n-1].end, p.end)
		default:
			out = append(out, p)
		}
	}
	return out, true
}

// output is the file with patches applied and anything appended.
func (f *file) output(patches []patch) []byte {
	var b bytes.Buffer
	at := 0
	for _, p := range patches {
		// Deletions that reach the end take the blank lines before them.
		if p.text == "" && p.end == len(f.source) && len(f.appended) == 0 {
			for at < p.start {
				prev := max(at, f.lineStart(p.start-1))
				if !f.blank(prev, p.start) {
					break
				}
				p.start = prev
			}
		}
		b.Write(f.source[at:p.start])
		b.WriteString(p.text)
		at = p.end
	}
	b.Write(f.source[at:])
	if len(f.appended) > 0 {
		out := b.Bytes()
		add := f.appended
		if len(out) == 0 {
			add = bytes.TrimPrefix(add, []byte(f.eol))
		} else if out[len(out)-1] != '\n' {
			b.WriteString(f.eol)
		}
		b.Write(add)
	}
	if f.formatted {
		return hclwrite.Format(b.Bytes())
	}
	return b.Bytes()
}

func (f *file) lineStart(at int) int { return bytes.LastIndexByte(f.source[:at], '\n') + 1 }

// nextLine is the start of the line after at, or the end of the file.
func (f *file) nextLine(at int) int {
	if i := bytes.IndexByte(f.source[at:], '\n'); i >= 0 {
		return at + i + 1
	}
	return len(f.source)
}

func (f *file) indent(at int) string {
	line := f.source[f.lineStart(at):]
	return string(line[:len(line)-len(bytes.TrimLeft(line, " \t"))])
}

func (f *file) blank(from, to int) bool { return len(bytes.TrimSpace(f.source[from:to])) == 0 }

func (f *file) inline(r hcl.Range) bool {
	return bytes.IndexByte(f.source[r.Start.Byte:r.End.Byte], '\n') < 0
}

func (f *file) token(at int) int {
	return sort.Search(len(f.tokens), func(i int) bool { return f.tokens[i].Range.Start.Byte >= at })
}

func (f *file) commented(r hcl.Range) bool {
	for i := f.token(r.Start.Byte); i < len(f.tokens) && f.tokens[i].Range.Start.Byte < r.End.Byte; i++ {
		if f.tokens[i].Type == hclsyntax.TokenComment {
			return true
		}
	}
	return false
}

// awkward reports a layout where items cannot be added or removed by line:
// leading commas, or a heredoc, which nothing may follow.
func (f *file) awkward(r hcl.Range) bool {
	for i := f.token(r.Start.Byte); i < len(f.tokens) && f.tokens[i].Range.Start.Byte < r.End.Byte; i++ {
		at := f.tokens[i].Range.Start.Byte
		switch f.tokens[i].Type {
		case hclsyntax.TokenOHeredoc:
			return true
		case hclsyntax.TokenComma:
			if f.blank(f.lineStart(at), at) {
				return true
			}
		}
	}
	return false
}

// after is where an item ending at end stops once its comma and the comments on
// its line are counted.
func (f *file) after(end int) (stop int, comma bool, comment string) {
	stop = end
	for _, t := range f.tokens[f.token(end):] {
		switch t.Type {
		case hclsyntax.TokenComma:
			comma = true
		case hclsyntax.TokenComment:
			comment = strings.TrimRight(string(t.Bytes), "\r\n")
			if bytes.HasSuffix(t.Bytes, []byte("\n")) {
				return t.Range.End.Byte, comma, comment
			}
		default:
			return stop, comma, comment
		}
		stop = t.Range.End.Byte
	}
	return stop, comma, comment
}

// cut removes an argument or item: whole lines when it has them to itself.
func (f *file) cut(r hcl.Range) patch { return f.cutItem(r, false) }

// cutItem also takes the comma before the last item of a one-line list or object.
func (f *file) cutItem(r hcl.Range, last bool) patch {
	end, _, _ := f.after(r.End.Byte)
	start := f.lineStart(r.Start.Byte)
	if f.blank(start, r.Start.Byte) {
		if end > 0 && f.source[end-1] == '\n' {
			return patch{start, end, ""}
		}
		if next := f.nextLine(end); f.blank(end, next) {
			return patch{start, next, ""}
		}
	}
	for end < len(f.source) && f.source[end] == ' ' {
		end++
	}
	start = r.Start.Byte
	if last {
		before := bytes.TrimRight(f.source[:start], " \t")
		if bytes.HasSuffix(before, []byte(",")) {
			start = len(before) - 1
			for end > r.End.Byte && f.source[end-1] == ' ' {
				end--
			}
		}
	}
	return patch{start, end, ""}
}

// cutBlock removes a block and the comment lines touching it. A top-level block
// takes one blank line with it.
func (f *file) cutBlock(b *hclsyntax.Block, spaced bool) patch {
	start := b.TypeRange.Start.Byte
	if line := f.lineStart(start); f.blank(line, start) {
		start = line
		for i := f.token(start) - 1; i >= 0; i-- {
			t := f.tokens[i]
			if t.Type != hclsyntax.TokenComment {
				break
			}
			line := f.lineStart(t.Range.Start.Byte)
			gap := bytes.Count(f.source[t.Range.End.Byte:start], []byte("\n"))
			if bytes.HasSuffix(t.Bytes, []byte("\n")) {
				gap++
			}
			if gap != 1 || !f.blank(line, t.Range.Start.Byte) || !f.blank(t.Range.End.Byte, start) {
				break
			}
			start = line
		}
	}
	end, _, _ := f.after(b.CloseBraceRange.End.Byte)
	if end == 0 || f.source[end-1] != '\n' {
		end = f.nextLine(end)
	}
	if !spaced {
		return patch{start, end, ""}
	}
	switch next := f.nextLine(end); {
	case next > end && f.blank(end, next):
		end = next
	case end == len(f.source) && start > 0:
		if prev := f.lineStart(start - 1); f.blank(prev, start) {
			start = prev
		}
	}
	return patch{start, end, ""}
}

// element is a new item to put before items[before], or at the end.
type element struct {
	before        int
	text, comment string
}

// splice drops and adds items of the object or list at r and keeps the inner
// changes. A one-line one stays on one line, and an empty one opens up. It fails
// on awkward layouts, and where rewriting would lose a comment.
func (f *file) splice(r hcl.Range, items []hcl.Range, drop []int, add []element, inner []patch, list bool) ([]patch, bool) {
	from, shut := r.Start.Byte, r.End.Byte-1
	if f.awkward(r) {
		return nil, false
	}
	if len(items) == 0 {
		if len(add) == 0 {
			return inner, true
		}
		indent := f.indent(from)
		var text strings.Builder
		for _, e := range add {
			text.WriteString(f.eol + indent + "  " + e.text + ",")
		}
		if f.blank(from+1, shut) {
			return []patch{{from + 1, shut, text.String() + f.eol + indent}}, true
		}
		pos := f.lineStart(shut)
		if pos <= from {
			return nil, false
		}
		return []patch{{pos, pos, strings.TrimPrefix(text.String(), f.eol) + f.eol}}, true
	}
	if f.inline(r) {
		return f.spliceLine(r, items, drop, add, inner, list)
	}
	patches := inner
	for _, i := range drop {
		patches = append(patches, f.cut(items[i]))
	}
	last := len(items) - 1
	end, comma, _ := f.after(items[last].End.Byte)
	indent := f.indent(items[last].Start.Byte)
	tail := ""
	if list || comma {
		tail = ","
	}
	line := func(e element) string {
		text := e.text + tail
		if e.comment != "" {
			text += " " + e.comment
		}
		return text
	}
	var atEnd []string
	for _, e := range add {
		if e.before > last {
			atEnd = append(atEnd, line(e))
			continue
		}
		at := items[e.before].Start.Byte
		if start := f.lineStart(at); f.blank(start, at) {
			patches = append(patches, patch{start, start, indent + line(e) + f.eol})
		} else if e.comment == "" {
			patches = append(patches, patch{at, at, e.text + ", "})
		} else {
			return nil, false
		}
	}
	if len(atEnd) == 0 {
		return patches, true
	}
	pos := end
	if pos == 0 || f.source[pos-1] != '\n' {
		pos = f.nextLine(end)
	}
	shared := pos > shut // the closing bracket is on the last item's line
	if !comma && !slices.Contains(drop, last) && (list || shared) {
		patches = append(patches, patch{items[last].End.Byte, items[last].End.Byte, ","})
	}
	if shared {
		text := f.eol + indent + strings.Join(atEnd, f.eol+indent)
		// A line comment must not swallow the closing bracket.
		if add[len(add)-1].comment != "" {
			text += f.eol + f.indent(from)
		}
		return append(patches, patch{end, end, text}), true
	}
	return append(patches, patch{pos, pos, indent + strings.Join(atEnd, f.eol+indent) + f.eol}), true
}

func (f *file) spliceLine(r hcl.Range, items []hcl.Range, drop []int, add []element, inner []patch, list bool) ([]patch, bool) {
	switch {
	case len(add) == 0:
		for _, i := range drop {
			inner = append(inner, f.cutItem(items[i], i == len(items)-1))
		}
		return inner, true
	case len(drop) == 0 && add[0].before == len(items):
		var text []string
		for _, e := range add {
			text = append(text, e.text)
		}
		end, sep := items[len(items)-1].End.Byte, ", "
		if stop, comma, _ := f.after(end); comma {
			end, sep = stop, " "
		}
		return append(inner, patch{end, end, sep + strings.Join(text, ", ")}), true
	}
	if f.commented(r) {
		return nil, false
	}
	var parts []string
	for i := 0; i <= len(items); i++ {
		for _, e := range add {
			if e.before == i {
				parts = append(parts, e.text)
			}
		}
		if i < len(items) && !slices.Contains(drop, i) {
			parts = append(parts, f.slice(items[i], inner))
		}
	}
	text := strings.Join(parts, ", ")
	if !list {
		text = " " + text + " "
	}
	return []patch{{r.Start.Byte + 1, r.End.Byte - 1, text}}, true
}

// slice is the text of r with the patches inside it applied.
func (f *file) slice(r hcl.Range, patches []patch) string {
	var b strings.Builder
	at := r.Start.Byte
	sorted, _ := merge(nil, patches)
	for _, p := range sorted {
		if p.start >= at && p.end <= r.End.Byte {
			b.Write(f.source[at:p.start])
			b.WriteString(p.text)
			at = p.end
		}
	}
	b.Write(f.source[at:r.End.Byte])
	return b.String()
}
