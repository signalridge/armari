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
		if dataSlice, hasData := obj["data"].([]any); hasData {
			return renderTable(stdout, dataSlice, obj)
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
		if m, ok := item.(map[string]any); ok {
			_, _ = fmt.Fprintf(stderr, "warning [%v]: %v\n", m["code"], m["details"])
		}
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
	preferred := []string{"id", "title", "year", "venueShort", "doi", "citationKey", "status", "name"}
	var cols []string
	seen := make(map[string]bool)
	for _, k := range preferred {
		if _, ok := sample[k]; ok {
			cols = append(cols, k)
			seen[k] = true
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
