package query

import (
	"fmt"
	"strings"
)

// CompileFilter compiles a Filter into a parameterized SQL WHERE clause fragment
// against the `papers` table schema from migrations/0001_init.sql.
//
// If filter is empty, it returns ("", nil, nil). All user-provided values are
// passed via SQL placeholders (?) and never interpolated into the SQL string.
func CompileFilter(filter Filter) (where string, args []any, err error) {
	if filter.Empty() {
		return "", nil, nil
	}
	var c compiler
	sqlStr, err := c.compileExpr(filter.Expr)
	if err != nil {
		return "", nil, err
	}
	return sqlStr, c.args, nil
}

type compiler struct {
	args []any
}

func (c *compiler) addArg(v any) {
	c.args = append(c.args, v)
}

func (c *compiler) compileExpr(e Expr) (string, error) {
	switch n := e.(type) {
	case nil:
		return "", nil
	case AndExpr:
		l, err := c.compileExpr(n.Left)
		if err != nil {
			return "", err
		}
		r, err := c.compileExpr(n.Right)
		if err != nil {
			return "", err
		}
		return "(" + l + " AND " + r + ")", nil
	case OrExpr:
		l, err := c.compileExpr(n.Left)
		if err != nil {
			return "", err
		}
		r, err := c.compileExpr(n.Right)
		if err != nil {
			return "", err
		}
		return "(" + l + " OR " + r + ")", nil
	case NotExpr:
		inner, err := c.compileExpr(n.Child)
		if err != nil {
			return "", err
		}
		return "NOT (" + inner + ")", nil
	case FieldExpr:
		return c.compileField(n)
	case TermExpr:
		return "", fmt.Errorf("query: filter cannot contain full-text term %q", n.Value)
	default:
		return "", fmt.Errorf("query: unsupported expression node %T", e)
	}
}

func sqlCompareOp(op CompareOp) (string, error) {
	switch op {
	case "", OpEq:
		return "=", nil
	case OpGt:
		return ">", nil
	case OpGe:
		return ">=", nil
	case OpLt:
		return "<", nil
	case OpLe:
		return "<=", nil
	default:
		return "", fmt.Errorf("query: unsupported comparison operator %q", op)
	}
}

func (c *compiler) compileField(f FieldExpr) (string, error) {
	switch f.Field {
	case FieldTag:
		if f.Value == "" {
			return "", fmt.Errorf("query: empty tag value")
		}
		c.addArg(f.Value)
		return `papers.id IN (SELECT pt.paper_id FROM paper_tags pt JOIN tags t ON t.id = pt.tag_id WHERE LOWER(t.name) = LOWER(?))`, nil

	case FieldCollection:
		if f.Value == "" {
			return "", fmt.Errorf("query: empty collection value")
		}
		c.addArg(f.Value)
		c.addArg(f.Value)
		return `papers.id IN (SELECT cp.paper_id FROM collection_papers cp JOIN collections col ON col.id = cp.collection_id WHERE col.id = ? OR LOWER(col.name) = LOWER(?))`, nil

	case FieldAuthor:
		if f.Value == "" {
			return "", fmt.Errorf("query: empty author value")
		}
		for range 6 {
			c.addArg(f.Value)
		}
		return `papers.id IN (` +
			`SELECT pc.paper_id FROM paper_creators pc ` +
			`JOIN creators cr ON cr.id = pc.creator_id ` +
			`WHERE pc.role = 'author' AND (` +
			`LOWER(cr.family) = LOWER(?) OR ` +
			`LOWER(cr.given) = LOWER(?) OR ` +
			`LOWER(TRIM(cr.given || ' ' || cr.family)) = LOWER(?) OR ` +
			`LOWER(cr.family || cr.given) = LOWER(?) OR ` +
			`(cr.family <> '' AND cr.given <> '' AND LOWER(cr.family || ', ' || cr.given) = LOWER(?)) OR ` +
			`LOWER(COALESCE(cr.literal, '')) = LOWER(?)` +
			`))`, nil

	case FieldVenue:
		val := strings.TrimSpace(f.Value)
		if val == "" {
			return "", fmt.Errorf("query: empty venue value")
		}
		c.addArg(val)
		c.addArg(val)
		normToken := normalizeVenueToken(val)
		if normToken == "" {
			return `(LOWER(papers.venue) = LOWER(?) OR LOWER(papers.venue_short) = LOWER(?))`, nil
		}
		c.addArg("% " + escapeLike(normToken) + " %")
		return `(LOWER(papers.venue) = LOWER(?) OR LOWER(papers.venue_short) = LOWER(?) OR (' ' || REPLACE(REPLACE(REPLACE(REPLACE(LOWER(papers.venue), '(', ' '), ')', ' '), '/', ' '), ',', ' ') || ' ') LIKE ? ESCAPE '\')`, nil

	case FieldTitle:
		val := strings.TrimSpace(f.Value)
		if val == "" {
			return "", fmt.Errorf("query: empty title value")
		}
		c.addArg("%" + escapeLike(val) + "%")
		return `papers.title LIKE ? ESCAPE '\'`, nil

	case FieldKey:
		val := strings.TrimSpace(strings.TrimPrefix(f.Value, "@"))
		if val == "" {
			return "", fmt.Errorf("query: empty key value")
		}
		c.addArg(val)
		return `COALESCE(papers.citation_key, '') = ? COLLATE NOCASE`, nil

	case FieldAdded:
		where, ok := c.compileAdded(f)
		if !ok {
			return "", fmt.Errorf("query: unsupported added value %q", f.Value)
		}
		return where, nil

	case FieldYear:
		opSQL, err := sqlCompareOp(f.Op)
		if err != nil {
			return "", err
		}
		c.addArg(f.IntVal)
		// Wrap with COALESCE(..., 0) so NOT (year >= ?) handles NULL years consistently.
		return fmt.Sprintf(`COALESCE(papers.year %s ?, 0)`, opSQL), nil

	case FieldRating:
		opSQL, err := sqlCompareOp(f.Op)
		if err != nil {
			return "", err
		}
		if f.IntVal < 0 || f.IntVal > 5 {
			return "", fmt.Errorf("query: rating %d out of range [0,5]", f.IntVal)
		}
		c.addArg(f.IntVal)
		return fmt.Sprintf(`papers.rating %s ?`, opSQL), nil

	case FieldType:
		norm := strings.ToLower(f.Value)
		switch norm {
		case "article", "conference", "preprint", "book", "chapter", "thesis", "report", "other":
			c.addArg(norm)
			return `papers.type = ?`, nil
		default:
			return "", fmt.Errorf("query: unsupported type %q", f.Value)
		}

	case FieldIs:
		norm := strings.ToLower(f.Value)
		switch norm {
		case "unread", "reading", "read":
			c.addArg(norm)
			return `papers.read_status = ?`, nil
		case "flagged":
			return `papers.flagged = 1`, nil
		case "private":
			return `papers.private = 1`, nil
		case "retracted", "concern":
			// Cached by the retraction checker in extra.retraction.status (spec §6.2).
			c.addArg(norm)
			return `COALESCE(json_extract(papers.extra, '$.retraction.status'), '') = ?`, nil
		case "unfiled":
			return `NOT EXISTS (SELECT 1 FROM collection_papers cp WHERE cp.paper_id = papers.id)`, nil
		case "draft", "needs_review", "ok":
			c.addArg(norm)
			return `papers.status = ?`, nil
		default:
			return "", fmt.Errorf("query: unsupported is value %q", f.Value)
		}

	case FieldHas:
		norm := strings.ToLower(f.Value)
		switch norm {
		case "pdf":
			return `EXISTS (SELECT 1 FROM attachments att WHERE att.paper_id = papers.id AND att.content_type = 'application/pdf')`, nil
		case "attachment":
			return `EXISTS (SELECT 1 FROM attachments att WHERE att.paper_id = papers.id)`, nil
		case "note", "notes":
			return `EXISTS (SELECT 1 FROM notes n WHERE n.paper_id = papers.id)`, nil
		case "annotation", "annotations":
			return `EXISTS (SELECT 1 FROM annotations ann JOIN attachments att ON att.id = ann.attachment_id WHERE att.paper_id = papers.id)`, nil
		case "tag", "tags":
			return `EXISTS (SELECT 1 FROM paper_tags pt WHERE pt.paper_id = papers.id)`, nil
		case "abstract":
			return `papers.abstract <> ''`, nil
		case "doi":
			return `(papers.doi IS NOT NULL AND papers.doi <> '')`, nil
		case "arxiv":
			return `(papers.arxiv_id IS NOT NULL AND papers.arxiv_id <> '')`, nil
		default:
			return "", fmt.Errorf("query: unsupported has value %q", f.Value)
		}

	case FieldSHA256:
		prefix, err := validateSHA256Prefix(f.Pos, f.Value)
		if err != nil {
			return "", err
		}
		if len(prefix) == 64 {
			c.addArg(prefix)
			return `EXISTS (SELECT 1 FROM attachments att WHERE att.paper_id = papers.id AND att.sha256 = ?)`, nil
		}
		c.addArg(prefix)
		c.addArg(prefix + "g")
		return `EXISTS (SELECT 1 FROM attachments att WHERE att.paper_id = papers.id AND att.sha256 >= ? AND att.sha256 < ?)`, nil

	case FieldOrigin:
		val := strings.TrimSpace(f.Value)
		if val == "" {
			return "", fmt.Errorf("query: empty origin value")
		}
		norm := strings.ToLower(val)
		if norm == "mcp" {
			return `(LOWER(papers.origin) = 'mcp' OR LOWER(papers.origin) LIKE 'mcp:%')`, nil
		}
		c.addArg(norm)
		return `LOWER(papers.origin) = ?`, nil

	default:
		return "", fmt.Errorf("query: unsupported field %q", f.Field)
	}
}

var venueDelimiterReplacer = strings.NewReplacer("(", " ", ")", " ", "/", " ", ",", " ")

func normalizeVenueToken(s string) string {
	return strings.TrimSpace(venueDelimiterReplacer.Replace(strings.ToLower(s)))
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}
