package agentsession

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// mailboxJSON validates the complete document, but retains only the mailbox
// fields. Decoder.Decode buffers a whole value, including ignored transcripts;
// Decoder.Token also allocates whole ignored strings. Neither bounds this read.
// The projected object is decoded by encoding/json to retain its field merging,
// null handling and type checks, including duplicate objects in legacy files.
type mailboxJSON struct {
	ctx      context.Context
	r        io.Reader
	buf      [32 << 10]byte
	pos, end int
	offset   int64
	readErr  error
	out      []byte
	key      []byte
	replay   bool
	messages bool
}

type mailboxJSONMode uint8

const (
	mailboxSkip mailboxJSONMode = iota
	mailboxRaw
	mailboxRoot
	mailboxFields
	mailboxConfig
	mailboxReplayRuns
	mailboxReplayRun
)

func (p *mailboxJSON) peek() (byte, error) {
	if p.pos == p.end {
		if err := p.ctx.Err(); err != nil {
			return 0, err
		}
		if p.readErr != nil {
			return 0, p.readErr
		}
		var err error
		p.end, err = p.r.Read(p.buf[:])
		p.pos = 0
		p.readErr = err
		if p.end == 0 {
			if err == nil {
				return 0, io.ErrNoProgress
			}
			return 0, err
		}
	}
	return p.buf[p.pos], nil
}

func (p *mailboxJSON) take(raw bool) (byte, error) {
	c, err := p.peek()
	if err == nil {
		p.pos++
		p.offset++
		if raw {
			p.out = append(p.out, c)
		}
	}
	return c, err
}

func (p *mailboxJSON) space() (byte, error) {
	for {
		c, err := p.peek()
		if err != nil {
			return 0, err
		}
		if c != ' ' && c != '\n' && c != '\r' && c != '\t' {
			return c, nil
		}
		p.pos++
		p.offset++
	}
}

func (p *mailboxJSON) invalid() error {
	return fmt.Errorf("invalid mailbox JSON at byte %d", p.offset)
}

// string scans without materializing skipped strings, including giant keys.
// A selected field name needs at most 6 bytes per rune for JSON escapes.
func (p *mailboxJSON) string(raw, key bool) error {
	if _, err := p.take(raw); err != nil {
		return err
	} // opening quote
	if key {
		p.key = append(p.key[:0], '"')
	}
	for {
		if _, err := p.peek(); err != nil {
			return err
		}
		start := p.pos
		for p.pos < p.end {
			c := p.buf[p.pos]
			if c == '"' || c == '\\' || c < 0x20 {
				break
			}
			p.pos++
		}
		chunk := p.buf[start:p.pos]
		p.offset += int64(len(chunk))
		if raw {
			p.out = append(p.out, chunk...)
		}
		if key && len(p.key) <= 128 {
			n := min(len(chunk), 129-len(p.key))
			p.key = append(p.key, chunk[:n]...)
		}
		if p.pos == p.end {
			continue
		}
		c, err := p.take(raw)
		if err != nil {
			return err
		}
		if key && len(p.key) <= 128 {
			p.key = append(p.key, c)
		}
		switch {
		case c == '"':
			return nil
		case c < 0x20:
			return p.invalid()
		case c == '\\':
			c, err = p.take(raw)
			if err != nil {
				return err
			}
			if key && len(p.key) <= 128 {
				p.key = append(p.key, c)
			}
			switch c {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				for range 4 {
					h, err := p.take(raw)
					if err != nil {
						return err
					}
					if key && len(p.key) <= 128 {
						p.key = append(p.key, h)
					}
					if !(h >= '0' && h <= '9' || h >= 'a' && h <= 'f' || h >= 'A' && h <= 'F') {
						return p.invalid()
					}
				}
			default:
				return p.invalid()
			}
		}
	}
}

func (p *mailboxJSON) field(mode mailboxJSONMode) (string, mailboxJSONMode) {
	if len(p.key) > 128 {
		return "", mailboxSkip
	}
	var key string
	if json.Unmarshal(p.key, &key) != nil {
		return "", mailboxSkip
	}
	switch mode {
	case mailboxRoot:
		if p.messages && strings.EqualFold(key, "messages") {
			return "messages", mailboxRaw
		}
		if strings.EqualFold(key, "subagent") {
			return "subagent", mailboxFields
		}
	case mailboxFields:
		if p.replay {
			if strings.EqualFold(key, "Runs") {
				if p.messages {
					return "Runs", mailboxRaw
				}
				return "Runs", mailboxReplayRuns
			}
			if strings.EqualFold(key, "UpdatedAt") {
				return "UpdatedAt", mailboxRaw
			}
			if p.messages && strings.EqualFold(key, "Result") {
				return "Result", mailboxRaw
			}
			if p.messages && strings.EqualFold(key, "Events") {
				return "Events", mailboxRaw
			}
		}
		switch {
		case strings.EqualFold(key, "config"):
			return "config", mailboxConfig
		case strings.EqualFold(key, "status"):
			return "status", mailboxRaw
		case !p.replay && strings.EqualFold(key, "parent_requests"):
			return "parent_requests", mailboxRaw
		case strings.EqualFold(key, "archived"):
			return "archived", mailboxRaw
		}
	case mailboxReplayRun:
		for _, name := range []string{"run_id", "parent_id", "parent_session_id", "started_at"} {
			if strings.EqualFold(key, name) {
				return name, mailboxRaw
			}
		}
	case mailboxConfig:
		for _, name := range []string{"ParentID", "ParentSessionID", "WorkDir", "project_dir", "swarm_id", "workspace_mode"} {
			if strings.EqualFold(key, name) {
				return name, mailboxRaw
			}
		}
		if p.replay {
			for _, name := range []string{"ParentID", "ParentSessionID", "Description", "WorkDir"} {
				if strings.EqualFold(key, name) {
					return name, mailboxRaw
				}
			}
		}
		if strings.EqualFold(key, "id") {
			return "ID", mailboxRaw
		}
	}
	return "", mailboxSkip
}

func (p *mailboxJSON) value(mode mailboxJSONMode, depth int) error {
	c, err := p.space()
	if err != nil {
		return err
	}
	raw := mode == mailboxRaw
	project := mode > mailboxRaw
	switch c {
	case '{', '[':
		if depth >= 10000 {
			return p.invalid()
		}
		object := c == '{'
		close := byte(']')
		if object {
			close = '}'
		}
		_, _ = p.take(raw)
		if project {
			p.out = append(p.out, c)
		}
		c, err = p.space()
		if err != nil {
			return err
		}
		first := true
		for c != close {
			child := mode
			if !object && project {
				child = mailboxSkip
				if mode == mailboxReplayRuns {
					child = mailboxReplayRun
					if !first {
						p.out = append(p.out, ',')
					}
					first = false
				}
			}
			if object {
				if c != '"' {
					return p.invalid()
				}
				if err := p.string(raw, project); err != nil {
					return err
				}
				if project {
					name, selected := p.field(mode)
					child = selected
					if child != mailboxSkip {
						if !first {
							p.out = append(p.out, ',')
						}
						p.out = append(p.out, '"')
						p.out = append(p.out, name...)
						p.out = append(p.out, '"', ':')
						first = false
					}
				}
				c, err = p.space()
				if err != nil {
					return err
				}
				if c != ':' {
					return p.invalid()
				}
				_, _ = p.take(raw)
			}
			if err := p.value(child, depth+1); err != nil {
				return err
			}
			c, err = p.space()
			if err != nil {
				return err
			}
			if c == close {
				break
			}
			if c != ',' {
				return p.invalid()
			}
			_, _ = p.take(raw)
			c, err = p.space()
			if err != nil {
				return err
			}
			if c == close {
				return p.invalid()
			}
		}
		_, _ = p.take(raw)
		if project {
			p.out = append(p.out, close)
		}
		return nil
	case '"':
		if project {
			p.out = append(p.out, '"', '"')
		}
		return p.string(raw, false)
	case 't', 'f', 'n':
		literal := "null"
		if c == 't' {
			literal = "true"
		}
		if c == 'f' {
			literal = "false"
		}
		for i := range literal {
			b, err := p.take(raw || project)
			if err != nil {
				return err
			}
			if b != literal[i] {
				return p.invalid()
			}
		}
		return nil
	default:
		if project {
			p.out = append(p.out, '0')
		}
		return p.number(raw)
	}
}

func (p *mailboxJSON) number(raw bool) error {
	c, err := p.peek()
	if err != nil {
		return err
	}
	if c == '-' {
		_, _ = p.take(raw)
		c, err = p.peek()
		if err != nil {
			return err
		}
	}
	if c == '0' {
		_, _ = p.take(raw)
	} else if c >= '1' && c <= '9' {
		for c >= '0' && c <= '9' {
			_, _ = p.take(raw)
			c, err = p.peek()
			if err != nil && err != io.EOF {
				return err
			}
			if err == io.EOF {
				return nil
			}
		}
	} else {
		return p.invalid()
	}
	c, err = p.peek()
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	if c == '.' {
		_, _ = p.take(raw)
		if err := p.digits(raw); err != nil {
			return err
		}
	}
	c, err = p.peek()
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	if c == 'e' || c == 'E' {
		_, _ = p.take(raw)
		c, err = p.peek()
		if err != nil {
			return err
		}
		if c == '+' || c == '-' {
			_, _ = p.take(raw)
		}
		return p.digits(raw)
	}
	return nil
}

func (p *mailboxJSON) digits(raw bool) error {
	c, err := p.peek()
	if err != nil {
		return err
	}
	if c < '0' || c > '9' {
		return p.invalid()
	}
	for c >= '0' && c <= '9' {
		_, _ = p.take(raw)
		c, err = p.peek()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *mailboxJSON) decode(dst any) error {
	if err := p.value(mailboxRoot, 0); err != nil {
		return err
	}
	if _, err := p.space(); err != io.EOF {
		if err != nil {
			return err
		}
		return p.invalid()
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	return json.Unmarshal(p.out, dst)
}
