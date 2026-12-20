package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/signalridge/armari/internal/platform/errs"
)

func isTerminalAny(v any) bool {
	f, ok := v.(*os.File)
	if !ok || f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	return isTerminalFile(f)
}

func defaultIsTerminal(w io.Writer) bool {
	return isTerminalAny(w)
}

func defaultIsInputTerminal(r io.Reader) bool {
	return isTerminalAny(r)
}

func printError(stderr io.Writer, asJSON bool, err error) {
	if stderr == nil || err == nil {
		return
	}
	e := errs.FromError(err)
	if asJSON {
		b, merr := json.Marshal(struct {
			Error *errs.Error `json:"error"`
		}{Error: e})
		if merr == nil {
			_, _ = fmt.Fprintf(stderr, "%s\n", b)
			return
		}
	}
	if e.CommitState == errs.CommitNotCommitted {
		_, _ = fmt.Fprintf(stderr, "armari [%s]: %s (未做任何改动 / nothing was changed)\n", e.Code, e.Message)
		return
	}
	_, _ = fmt.Fprintf(stderr, "armari [%s]: %s\n", e.Code, e.Message)
}

func renderSuccessOutput(stdout, stderr io.Writer, flags *GlobalFlags, rawJSON []byte) error {
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}

	if flags != nil && flags.JSON {
		_, err := fmt.Fprintf(stdout, "%s\n", trimmed)
		return err
	}
	if flags != nil && flags.Quiet {
		return nil
	}

	var decoded any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		_, werr := fmt.Fprintf(stdout, "%s\n", trimmed)
		return werr
	}

	if obj, ok := decoded.(map[string]any); ok {
		printWarnings(stderr, obj["warnings"])
		if forestSlice, hasForest := obj["forest"].([]any); hasForest && len(forestSlice) > 0 {
			return renderForest(stdout, forestSlice, obj)
		}
		if dataSlice, hasData := obj["data"].([]any); hasData {
			return renderTable(stdout, dataSlice, obj)
		}
		if listKey, listSlice, ok := primaryListField(obj); ok {
			return renderObjectWithList(stdout, obj, listKey, listSlice)
		}
		return renderObject(stdout, obj)
	}
	if arr, ok := decoded.([]any); ok {
		return renderTable(stdout, arr, nil)
	}
	_, err := fmt.Fprintf(stdout, "%v\n", decoded)
	return err
}

func printWarnings(stderr io.Writer, raw any) {
	if stderr == nil {
		return
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return
	}
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		code := m["code"]
		details := m["details"]
		if details == nil {
			_, _ = fmt.Fprintf(stderr, "warning [%v]\n", code)
			continue
		}
		if dm, ok := details.(map[string]any); ok {
			if len(dm) == 0 {
				_, _ = fmt.Fprintf(stderr, "warning [%v]\n", code)
				continue
			}
			if reason, ok := dm["reason"].(string); ok && len(dm) == 1 && strings.TrimSpace(reason) != "" {
				_, _ = fmt.Fprintf(stderr, "warning [%v]: %s\n", code, reason)
				continue
			}
			keys := sortedMapKeys(dm)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s=%v", k, dm[k]))
			}
			_, _ = fmt.Fprintf(stderr, "warning [%v]: %s\n", code, strings.Join(parts, ", "))
			continue
		}
		_, _ = fmt.Fprintf(stderr, "warning [%v]: %v\n", code, details)
	}
}

func renderTable(stdout io.Writer, rows []any, meta map[string]any) error {
	if len(rows) == 0 {
		_, err := fmt.Fprintln(stdout, "(0 items)")
		return err
	}

	firstMap, ok := rows[0].(map[string]any)
	if !ok {
		for _, r := range rows {
			if _, err := fmt.Fprintf(stdout, "%v\n", r); err != nil {
				return err
			}
		}
		return nil
	}

	cols := selectTableColumns(firstMap)
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, strings.Join(cols, "\t"))
	for _, r := range rows {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		vals := make([]string, len(cols))
		for i, c := range cols {
			vals[i] = formatScalar(m[c])
		}
		_, _ = fmt.Fprintln(tw, strings.Join(vals, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if meta != nil {
		if next, ok := meta["nextCursor"].(string); ok && next != "" {
			_, _ = fmt.Fprintf(stdout, "nextCursor: %s\n", next)
		}
	}
	return nil
}

func selectTableColumns(sample map[string]any) []string {
	preferred := []string{
		"library", "id", "paperId", "name", "title", "year", "venueShort", "venue",
		"score", "citationKey", "doi", "status", "current", "available", "paperCount",
		"attachmentDir", "kind", "level", "pages", "section", "line", "text",
		"tokens", "role", "pageCount", "label", "query", "caption", "rows",
	}
	var cols []string
	seen := make(map[string]bool)
	for _, k := range preferred {
		if _, ok := sample[k]; ok {
			cols = append(cols, k)
			seen[k] = true
			if len(cols) >= 7 {
				break
			}
		}
	}
	if len(cols) == 0 {
		keys := sortedMapKeys(sample)
		for _, k := range keys {
			if len(cols) >= 6 {
				break
			}
			if !seen[k] {
				cols = append(cols, k)
				seen[k] = true
			}
		}
	}
	return cols
}

func primaryListField(obj map[string]any) (string, []any, bool) {
	for _, k := range []string{"libraries", "matches", "items", "attachments", "collections", "tags", "notes", "annotations", "jobs"} {
		if raw, exists := obj[k]; exists {
			if arr, ok := raw.([]any); ok {
				return k, arr, true
			}
		}
	}
	return "", nil, false
}

func renderObjectWithList(stdout io.Writer, obj map[string]any, listKey string, rows []any) error {
	// Print scalar header metadata (if any) before rendering the primary list.
	var headerKeys []string
	for k := range obj {
		if k == "warnings" || k == listKey || k == "nextCursor" {
			continue
		}
		headerKeys = append(headerKeys, k)
	}
	if len(headerKeys) > 0 {
		sort.Strings(headerKeys)
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		for _, k := range headerKeys {
			_, _ = fmt.Fprintf(tw, "%s:\t%s\n", k, formatScalar(obj[k]))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if listKey == "attachments" && len(rows) > 0 {
		if first, ok := rows[0].(map[string]any); ok {
			if _, hasNodes := first["nodes"]; hasNodes {
				return renderOutlineAttachments(stdout, rows)
			}
		}
	}
	return renderTable(stdout, rows, obj)
}

func renderOutlineAttachments(stdout io.Writer, attachments []any) error {
	for idx, raw := range attachments {
		att, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if idx > 0 {
			_, _ = fmt.Fprintln(stdout)
		}
		_, _ = fmt.Fprintf(stdout, "attachment %v (%v, status=%v, pages=%v)\n",
			att["attachmentId"], att["role"], att["status"], att["pageCount"])
		if nodes, ok := att["nodes"].([]any); ok && len(nodes) > 0 {
			if err := renderTable(stdout, nodes, nil); err != nil {
				return err
			}
		}
		if tables, ok := att["tables"].([]any); ok && len(tables) > 0 {
			_, _ = fmt.Fprintln(stdout, "tables:")
			if err := renderTable(stdout, tables, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func renderForest(stdout io.Writer, papers []any, meta map[string]any) error {
	for idx, raw := range papers {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if idx > 0 {
			_, _ = fmt.Fprintln(stdout)
		}
		libPrefix := ""
		if lib, ok := p["library"].(string); ok && lib != "" {
			libPrefix = "[" + lib + "] "
		}
		_, _ = fmt.Fprintf(stdout, "%s%v  %v  (score=%v)\n", libPrefix, p["paperId"], p["title"], formatScalar(p["score"]))
		if nodes, ok := p["nodes"].([]any); ok && len(nodes) > 0 {
			if err := renderTable(stdout, nodes, nil); err != nil {
				return err
			}
		}
	}
	if meta != nil {
		if next, ok := meta["nextCursor"].(string); ok && next != "" {
			_, _ = fmt.Fprintf(stdout, "nextCursor: %s\n", next)
		}
	}
	return nil
}

func renderObject(stdout io.Writer, obj map[string]any) error {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		if k == "warnings" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	for _, k := range keys {
		_, _ = fmt.Fprintf(tw, "%s:\t%s\n", k, formatScalar(obj[k]))
	}
	return tw.Flush()
}

func formatScalar(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case string:
		return x
	case []any:
		if len(x) == 0 {
			return "[]"
		}
		if len(x) <= 4 {
			allScalar := true
			parts := make([]string, len(x))
			for i, item := range x {
				switch item.(type) {
				case map[string]any, []any:
					allScalar = false
				default:
					parts[i] = fmt.Sprintf("%v", item)
				}
			}
			if allScalar {
				return strings.Join(parts, ", ")
			}
		}
		return fmt.Sprintf("[%d items]", len(x))
	case map[string]any:
		b, err := json.Marshal(x)
		if err != nil {
			return "{...}"
		}
		return string(b)
	default:
		return fmt.Sprintf("%v", x)
	}
}
