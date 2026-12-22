package query

import (
	"strconv"
	"strings"
	"time"
)

// addedBounds returns the half-open range [start, end) named by an added: value.
// A value is a local calendar year, month or day ("2026", "2026-12",
// "2026-12-23"), or a period ending now ("7d", "2w", "3m", "1y"), whose end is
// the zero time.
func addedBounds(value string, now time.Time) (start, end time.Time, ok bool) {
	for _, f := range []struct {
		layout              string
		years, months, days int
	}{
		{"2006-01-02", 0, 0, 1},
		{"2006-01", 0, 1, 0},
		{"2006", 1, 0, 0},
	} {
		if t, err := time.ParseInLocation(f.layout, value, now.Location()); err == nil {
			return t, t.AddDate(f.years, f.months, f.days), true
		}
	}
	if len(value) < 2 {
		return time.Time{}, time.Time{}, false
	}
	n, err := strconv.Atoi(value[:len(value)-1])
	if err != nil || n <= 0 || n > 10000 {
		return time.Time{}, time.Time{}, false
	}
	switch strings.ToLower(value[len(value)-1:]) {
	case "d":
		return now.AddDate(0, 0, -n), time.Time{}, true
	case "w":
		return now.AddDate(0, 0, -7*n), time.Time{}, true
	case "m":
		return now.AddDate(0, -n, 0), time.Time{}, true
	case "y":
		return now.AddDate(-n, 0, 0), time.Time{}, true
	}
	return time.Time{}, time.Time{}, false
}

func buildAddedExpr(t token) (FieldExpr, error) {
	_, end, ok := addedBounds(t.val, time.Now())
	if !ok {
		return FieldExpr{}, &SyntaxError{
			Pos:     t.valPos,
			Message: "added 的值必须是日期（2026、2026-12、2026-12-23）或时间段（7d、2w、3m、1y）",
		}
	}
	if end.IsZero() && t.hasOp {
		return FieldExpr{}, &SyntaxError{
			Pos:     t.opPos,
			Message: "added 的时间段（如 7d）不支持比较运算符；用 -added:7d 查找更早添加的文献",
		}
	}
	op := t.op
	if !t.hasOp {
		op = OpEq
	}
	return FieldExpr{Pos: t.pos, Field: FieldAdded, Op: op, HasOp: t.hasOp, Value: t.val}, nil
}

func (c *compiler) compileAdded(f FieldExpr) (string, bool) {
	start, end, ok := addedBounds(f.Value, time.Now())
	if !ok {
		return "", false
	}
	if end.IsZero() {
		c.addArg(start.UnixMilli())
		return `papers.added_at >= ?`, true
	}
	switch f.Op {
	case "", OpEq:
		c.addArg(start.UnixMilli())
		c.addArg(end.UnixMilli())
		return `(papers.added_at >= ? AND papers.added_at < ?)`, true
	case OpGt:
		c.addArg(end.UnixMilli())
		return `papers.added_at >= ?`, true
	case OpGe:
		c.addArg(start.UnixMilli())
		return `papers.added_at >= ?`, true
	case OpLt:
		c.addArg(start.UnixMilli())
		return `papers.added_at < ?`, true
	case OpLe:
		c.addArg(end.UnixMilli())
		return `papers.added_at < ?`, true
	}
	return "", false
}
