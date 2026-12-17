package viking

import (
	"context"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	overviewEntryLimit         = 100
	overviewFirstLine          = "first_line"
	interactiveOverviewTimeout = 60 * time.Second
)

// Keep an explicit directory read within the former single-request budget.
func (s *Store) readOverview(ctx context.Context, uri string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, interactiveOverviewTimeout)
	defer cancel()
	return assembleOverview(ctx, uri, s.children, s.overviewText)
}

func (s *Store) overviewText(ctx context.Context, uri, detail string) (string, error) {
	if detail == abstract {
		return s.client.Abstract(ctx, uri)
	}
	// OpenViking's Read limit is in lines. Fetch a short prefix in the
	// common case, but don't mistake a long run of blank lines for EOF.
	body, err := s.client.Read(ctx, uri, 0, 16)
	if err != nil {
		return "", err
	}
	if line := firstLinePreview(body); line != "" {
		return line, nil
	}
	body, err = s.client.Read(ctx, uri, 0, -1)
	return firstLinePreview(body), err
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

// assembleOverview reads direct children only. Both interactive reads and the
// background cache use the same layout, with their own per-request policies.
func assembleOverview(ctx context.Context, uri string, list func(context.Context, string) ([]entry, error), read func(context.Context, string, string) (string, error)) (string, error) {
	const scheme = "viking://"
	resource := strings.Trim(strings.TrimPrefix(uri, scheme), "/")
	uri = scheme + resource
	children, err := list(ctx, uri)
	if err != nil {
		return "", err
	}
	get := func(ctx context.Context, uri, detail string) (string, error) {
		text, err := read(ctx, uri, detail)
		if detail == abstract && Missing(err) {
			// The listed directory can exist before its async abstract does.
			return "", nil
		}
		if detail == abstract {
			text = strings.TrimSpace(text)
		}
		return text, err
	}
	parent, err := get(ctx, uri, abstract)
	if err != nil {
		return "", err
	}
	total := len(children)
	children = children[:min(total, overviewEntryLimit)]
	previews := make([]string, len(children))
	work, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	workers := min(4, len(children))
	var group sync.WaitGroup
	for worker := range workers {
		group.Go(func() {
			for i := worker; i < len(children) && work.Err() == nil; i += workers {
				child := children[i]
				detail := overviewFirstLine
				if child.dir {
					detail = abstract
				}
				text, err := get(work, child.uri, detail)
				if err != nil {
					cancel(err)
					return
				}
				previews[i] = text
			}
		})
	}
	group.Wait()
	if err := context.Cause(work); err != nil {
		return "", err
	}

	title := path.Base(resource)
	if resource == "" {
		title = scheme
	}
	var out strings.Builder
	fmt.Fprintf(&out, "# %s\n\n", oneLine(title))
	if parent != "" {
		fmt.Fprintf(&out, "%s\n\n", parent)
	}
	out.WriteString("## 目录导航")
	if len(children) > 0 {
		out.WriteByte('\n')
	}
	for i, child := range children {
		fmt.Fprintf(&out, "\n- [%s](%s)", linkLabel.Replace(oneLine(path.Base(child.uri))), markdownDestination(child.uri))
		if text := previews[i]; text != "" {
			out.WriteString("：")
			out.WriteString(strings.ReplaceAll(text, "\n", "\n  "))
		}
	}
	if total > len(children) {
		fmt.Fprintf(&out, "\n\n另有 %d 条条目。", total-len(children))
	}
	return out.String(), nil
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
