package session

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/solosw/solcode/internal/contextcompression"
)

// Summary contains only the fields needed to discover a replayable session.
type Summary struct {
	Metadata    Metadata
	HasMessages bool
	HasSubagent bool
}

type archiveRange struct{ start, size int64 }

// sessionJSON validates the entire document while projecting hot fields. Cold
// entries keep offsets in the open inode, not copies of their JSON or SDK values.
type sessionJSON struct {
	ctx         context.Context
	r           *bufio.Reader
	offset      int64
	out         []byte
	ranges      []archiveRange
	summary     bool
	sourcesSeen bool
	eager       bool
}

func (p *sessionJSON) peek() (byte, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	b, e := p.r.Peek(1)
	if e != nil {
		return 0, e
	}
	return b[0], nil
}
func (p *sessionJSON) take(raw bool) (byte, error) {
	b, e := p.r.ReadByte()
	if e == nil {
		p.offset++
		if raw {
			p.out = append(p.out, b)
		}
	}
	return b, e
}
func (p *sessionJSON) space() (byte, error) {
	for {
		b, e := p.peek()
		if e != nil {
			return 0, e
		}
		if !strings.ContainsRune(" \t\r\n", rune(b)) {
			return b, nil
		}
		p.take(false)
	}
}
func (p *sessionJSON) invalid() error { return fmt.Errorf("invalid session JSON at byte %d", p.offset) }

// Strings, including ignored values and keys, are scanned in bounded chunks.
func (p *sessionJSON) text(raw, key bool) (string, error) {
	p.take(raw)
	var name []byte
	for {
		if _, err := p.peek(); err != nil {
			return "", err
		}
		chunk, _ := p.r.Peek(p.r.Buffered())
		n := 0
		for n < len(chunk) && chunk[n] != '"' && chunk[n] != '\\' && chunk[n] >= 0x20 {
			n++
		}
		if raw {
			p.out = append(p.out, chunk[:n]...)
		}
		if key && len(name) <= 256 {
			name = append(name, chunk[:min(n, 257-len(name))]...)
		}
		p.r.Discard(n)
		p.offset += int64(n)
		if n == len(chunk) {
			continue
		}
		b, e := p.take(raw)
		if e != nil {
			return "", e
		}
		if b == '"' {
			if !key {
				return "", nil
			}
			var s string
			if len(name) > 256 {
				return "", nil
			}
			if e := json.Unmarshal(append(append([]byte{'"'}, name...), '"'), &s); e != nil {
				return "", e
			}
			return s, nil
		}
		if b < 0x20 {
			return "", p.invalid()
		}
		if key && len(name) <= 256 {
			name = append(name, b)
		}
		if b == '\\' {
			b, e = p.take(raw)
			if e != nil {
				return "", e
			}
			if key && len(name) <= 256 {
				name = append(name, b)
			}
			switch b {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				for range 4 {
					h, e := p.take(raw)
					if e != nil {
						return "", e
					}
					if !(h >= '0' && h <= '9' || h >= 'a' && h <= 'f' || h >= 'A' && h <= 'F') {
						return "", p.invalid()
					}
					if key && len(name) <= 256 {
						name = append(name, h)
					}
				}
			default:
				return "", p.invalid()
			}
		}
	}
}

// Modes: raw, skip, root, compression, sources, entry, summary messages.
func (p *sessionJSON) field(mode, key string) string {
	for _, name := range []string{"compression", "metadata", "summary", "message_timestamps", "messages", "subagent", "sources", "next_message", "next_block", "nudge", "forced", "version", "revision", "blocks", "active", "ref"} {
		if strings.EqualFold(key, name) {
			key = name
			break
		}
	}
	switch mode {
	case "root":
		switch key {
		case "compression":
			if !p.summary {
				return "compression"
			}
		case "metadata":
			return "raw"
		case "summary", "message_timestamps":
			if !p.summary {
				return "raw"
			}
		case "messages":
			if p.summary {
				return "messages"
			}
			return "raw"
		case "subagent":
			if p.summary {
				return "presence"
			}
			return "raw"
		}
	case "compression":
		switch key {
		case "sources":
			return "sources"
		case "next_message", "next_block", "nudge", "forced", "version", "revision", "blocks", "active":
			return "raw"
		}
	case "entry":
		if key == "ref" {
			return "raw"
		}
	}
	return "skip"
}

func (p *sessionJSON) value(mode string, depth int) error {
	b, e := p.space()
	if e != nil {
		return e
	}
	start := p.offset
	raw := mode == "raw"
	project := mode == "root" || mode == "compression" || mode == "sources" || mode == "entry" || mode == "messages"
	// A present RawMessage, including null, counts as a subagent.
	if mode == "presence" {
		if e := p.value("skip", depth); e != nil {
			return e
		}
		p.out = append(p.out, "null"...)
		return nil
	}
	if b == '{' || b == '[' {
		if depth >= 10000 {
			return p.invalid()
		}
		object := b == '{'
		close := byte(']')
		if object {
			close = '}'
		}
		p.take(raw)
		if project {
			p.out = append(p.out, b)
		}
		if mode == "sources" && !object {
			// encoding/json reuses slice elements on duplicate arrays, merging
			// omitted Entry fields. Preserve that rare legacy representation.
			if p.sourcesSeen {
				p.eager = true
			}
			p.sourcesSeen = true
			p.ranges = nil
		}
		first := true
		b, e = p.space()
		if e != nil {
			return e
		}
		for b != close {
			child := mode
			name := ""
			if project {
				child = "skip"
			}
			if object {
				if b != '"' {
					return p.invalid()
				}
				name, e = p.text(raw, project)
				if e != nil {
					return e
				}
				if project {
					child = p.field(mode, name)
				}
				b, e = p.space()
				if e != nil {
					return e
				}
				if b != ':' {
					return p.invalid()
				}
				p.take(raw)
			} else {
				if mode == "sources" {
					child = "entry"
				}
				if mode == "messages" {
					child = "presence"
				}
			}
			selected := project && child != "skip"
			if selected {
				if !first {
					p.out = append(p.out, ',')
				}
				first = false
				if object {
					key, _ := json.Marshal(name)
					p.out = append(p.out, key...)
					p.out = append(p.out, ':')
				}
			}
			if e = p.value(child, depth+1); e != nil {
				return e
			}
			b, e = p.space()
			if e != nil {
				return e
			}
			if b == close {
				break
			}
			if b != ',' {
				return p.invalid()
			}
			p.take(raw)
			b, e = p.space()
			if e != nil {
				return e
			}
			if b == close {
				return p.invalid()
			}
		}
		p.take(raw)
		if project {
			p.out = append(p.out, close)
		}
	} else if b == '"' {
		if project {
			p.out = append(p.out, '"', '"')
		}
		if _, e = p.text(raw, false); e != nil {
			return e
		}
	} else if b == 't' || b == 'f' || b == 'n' {
		literal := "null"
		if b == 't' {
			literal = "true"
		}
		if b == 'f' {
			literal = "false"
		}
		for i := range literal {
			c, e := p.take(raw || project)
			if e != nil {
				return e
			}
			if c != literal[i] {
				return p.invalid()
			}
		}
		if b == 'n' && (mode == "compression" || mode == "sources") {
			p.ranges = nil
			p.sourcesSeen = false
			p.eager = false
		}
	} else {
		if project {
			p.out = append(p.out, '0')
		}
		if e = p.number(raw); e != nil {
			return e
		}
	}
	if mode == "entry" {
		p.ranges = append(p.ranges, archiveRange{start, p.offset - start})
	}
	return nil
}

func (p *sessionJSON) number(raw bool) error {
	b, e := p.peek()
	if e != nil {
		return e
	}
	if b == '-' {
		p.take(raw)
		b, e = p.peek()
		if e != nil {
			return e
		}
	}
	if b == '0' {
		p.take(raw)
	} else {
		if b < '1' || b > '9' {
			return p.invalid()
		}
		if e = p.digits(raw); e != nil {
			return e
		}
	}
	b, e = p.peek()
	if e == io.EOF {
		return nil
	}
	if e != nil {
		return e
	}
	if b == '.' {
		p.take(raw)
		if e = p.digits(raw); e != nil {
			return e
		}
	}
	b, e = p.peek()
	if e == io.EOF {
		return nil
	}
	if e != nil {
		return e
	}
	if b == 'e' || b == 'E' {
		p.take(raw)
		b, e = p.peek()
		if e != nil {
			return e
		}
		if b == '+' || b == '-' {
			p.take(raw)
		}
		return p.digits(raw)
	}
	return nil
}
func (p *sessionJSON) digits(raw bool) error {
	b, e := p.peek()
	if e != nil {
		return e
	}
	if b < '0' || b > '9' {
		return p.invalid()
	}
	for b >= '0' && b <= '9' {
		p.take(raw)
		b, e = p.peek()
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
	}
	return nil
}
func (p *sessionJSON) decode(file *os.File) (*Session, error) {
	if e := p.value("root", 0); e != nil {
		return nil, e
	}
	if _, e := p.space(); e != io.EOF {
		if e != nil {
			return nil, e
		}
		return nil, p.invalid()
	}
	var saved Session
	if p.eager {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		if err := json.NewDecoder(file).Decode(&saved); err != nil {
			return nil, err
		}
		file.Close()
		return &saved, nil
	}
	if e := json.Unmarshal(p.out, &saved); e != nil {
		return nil, e
	}
	if saved.Compression != nil {
		if len(p.ranges) != len(saved.Compression.Sources) {
			return nil, fmt.Errorf("inconsistent archived sources")
		}
		archive := contextcompression.NewDiskArchive(file)
		for i, r := range p.ranges {
			saved.Compression.Sources[i] = archive.SnapshotEntry(saved.Compression.Sources[i].Ref, r.start, r.size)
		}
	}
	return &saved, nil
}

func readSession(ctx context.Context, file *os.File, summary bool) (*Session, error) {
	p := sessionJSON{ctx: ctx, r: bufio.NewReaderSize(file, 32<<10), summary: summary}
	return p.decode(file)
}

// Summary checks a single destination without materializing its transcript.
func (s *FileStore) Summary(ctx context.Context, id SessionID) (Summary, error) {
	file, err := os.Open(s.pathFor(id))
	if err != nil {
		return Summary{}, err
	}
	defer file.Close()
	saved, err := readSession(ctx, file, true)
	if err != nil {
		return Summary{}, err
	}
	if saved.Metadata.ID != id {
		return Summary{}, NotFoundError{ID: id}
	}
	return Summary{saved.Metadata, len(saved.Messages) > 0, len(saved.Subagent) > 0}, nil
}

func (s *FileStore) ListSummaries(ctx context.Context) ([]Summary, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	files, e := os.ReadDir(s.dir)
	if os.IsNotExist(e) {
		return nil, nil
	}
	if e != nil {
		return nil, fmt.Errorf("list sessions: %w", e)
	}
	summaries := make([]Summary, 0, len(files))
	for _, entry := range files {
		if e := ctx.Err(); e != nil {
			return nil, e
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := SessionID(strings.TrimSuffix(entry.Name(), ".json"))
		file, e := os.Open(s.pathFor(id))
		if e != nil {
			continue
		}
		saved, e := readSession(ctx, file, true)
		file.Close()
		if e != nil {
			continue
		}
		if saved.Metadata.ID == "" {
			saved.Metadata.ID = id
		}
		summaries = append(summaries, Summary{saved.Metadata, len(saved.Messages) > 0, len(saved.Subagent) > 0})
	}
	sort.SliceStable(summaries, func(i, j int) bool { return summaries[i].Metadata.UpdatedAt.After(summaries[j].Metadata.UpdatedAt) })
	return summaries, nil
}
