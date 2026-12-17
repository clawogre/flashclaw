package viking

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	overviewEntryLimit         = 100
	overviewFirstLine          = "first_line"
	previewPageLines           = 16
	interactiveOverviewTimeout = 60 * time.Second
)

type overviewPreview struct {
	text, unavailable string
	next              time.Time
}

type overviewChild struct {
	source entry
	overviewPreview
}

type overviewState struct {
	parent   overviewPreview
	children []overviewChild
	total    int
	listNext time.Time
}

// Keep an explicit directory read within the former single-request budget.
func (s *Store) readOverview(ctx context.Context, uri string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, interactiveOverviewTimeout)
	defer cancel()
	uri = overviewURI(uri)
	state, err := refreshOverview(ctx, uri, overviewState{}, time.Now, s.children, s.overviewText)
	if err != nil {
		return "", err
	}
	return state.render(uri), nil
}

func (s *Store) overviewText(ctx context.Context, uri, detail string) (string, error) {
	if detail == abstract {
		return s.client.Abstract(ctx, uri)
	}
	ctx = context.WithValue(ctx, previewRequestKey{}, true)
	// An empty page is EOF. Non-empty whitespace pages advance by the
	// requested line count; no preview ever uses an unbounded read.
	for offset := 0; ; offset += previewPageLines {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		body, err := s.client.Read(ctx, uri, offset, previewPageLines)
		if err != nil || body == "" {
			return "", err
		}
		if line := firstLinePreview(body); line != "" {
			return strings.Clone(line), nil
		}
	}
}

func firstLinePreview(body string) string {
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		n := 0
		for i := range line {
			if n == 100 {
				return line[:i]
			}
			n++
		}
		return line
	}
	return ""
}

func overviewURI(uri string) string {
	const scheme = "viking://"
	return scheme + strings.Trim(strings.TrimPrefix(uri, scheme), "/")
}

// A failed listing cannot replace membership. Once listed, each preview has
// its own expiry and failure state. Never mutate the published slice.
func refreshOverview(ctx context.Context, uri string, old overviewState, now func() time.Time, list func(context.Context, string) ([]entry, error), read func(context.Context, string, string) (string, error)) (overviewState, error) {
	state := old
	start := now()
	if start.Before(state.listNext) {
		state.children = slices.Clone(state.children)
	} else {
		rows, err := list(ctx, uri)
		if err != nil {
			return old, err
		}
		state.listNext = now().Add(cacheTTL)
		state.total = len(rows)
		rows = rows[:min(len(rows), overviewEntryLimit)]
		previous := make(map[entry]overviewPreview, len(old.children))
		for _, child := range old.children {
			previous[child.source] = child.overviewPreview
		}
		state.children = make([]overviewChild, len(rows))
		for i, row := range rows {
			state.children[i] = overviewChild{row, previous[row]}
		}
	}

	update := func(p *overviewPreview, target, detail string) {
		if start.Before(p.next) {
			return
		}
		text, err := read(ctx, target, detail)
		delay := cacheTTL
		switch {
		case err == nil:
			if detail == abstract {
				text = strings.TrimSpace(text)
			}
			p.text, p.unavailable = text, ""
		case errors.Is(err, errPreviewTooLarge):
			p.unavailable = "过大"
		default:
			p.unavailable = "暂未读到"
			delay = retryDelay
		}
		p.next = now().Add(delay)
	}
	var group sync.WaitGroup
	group.Go(func() { update(&state.parent, uri, abstract) })
	workers := min(4, len(state.children))
	for worker := range workers {
		group.Go(func() {
			for i := worker; i < len(state.children); i += workers {
				child := &state.children[i]
				detail := overviewFirstLine
				if child.source.dir {
					detail = abstract
				}
				update(&child.overviewPreview, child.source.uri, detail)
			}
		})
	}
	group.Wait()
	return state, nil
}

func (s overviewState) next() time.Time {
	next := s.listNext
	if s.parent.next.Before(next) {
		next = s.parent.next
	}
	for _, v := range s.children {
		if v.next.Before(next) {
			next = v.next
		}
	}
	return next
}

func (s overviewState) render(uri string) string {
	const scheme = "viking://"
	title := path.Base(strings.TrimPrefix(uri, scheme))
	if uri == scheme {
		title = scheme
	}
	var out strings.Builder
	fmt.Fprintf(&out, "# %s\n\n", oneLine(title))
	if s.parent.text != "" {
		fmt.Fprintf(&out, "%s\n\n", s.parent.text)
	}
	if s.parent.unavailable != "" {
		fmt.Fprintf(&out, "（目录 Abstract %s）\n\n", s.parent.unavailable)
	}
	out.WriteString("## 目录导航")
	if len(s.children) > 0 {
		out.WriteByte('\n')
	}
	for _, child := range s.children {
		fmt.Fprintf(&out, "\n- [%s](%s)", linkLabel.Replace(oneLine(path.Base(child.source.uri))), markdownDestination(child.source.uri))
		if child.text != "" {
			out.WriteString("：")
			out.WriteString(strings.ReplaceAll(child.text, "\n", "\n  "))
		}
		if child.unavailable != "" {
			if child.text != "" {
				out.WriteString("（旧预览，更新失败）")
			} else {
				fmt.Fprintf(&out, "：预览%s", child.unavailable)
			}
		}
	}
	if s.total > len(s.children) {
		fmt.Fprintf(&out, "\n\n另有 %d 条条目。", s.total-len(s.children))
	}
	return out.String()
}

var (
	flattenLines = strings.NewReplacer("\r", " ", "\n", " ")
	linkLabel    = strings.NewReplacer("\\", "\\\\", "[", `\[`, "]", `\]`)
	destination  = strings.NewReplacer("\\", "\\\\", "<", `\<`, ">", `\>`, "\r", "%0D", "\n", "%0A")
)

func oneLine(s string) string { return flattenLines.Replace(s) }

func markdownDestination(uri string) string {
	if strings.ContainsAny(uri, " ()<>\\\t\r\n") {
		return "<" + destination.Replace(uri) + ">"
	}
	return uri
}
