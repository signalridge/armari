package cite

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
)

var entryTypeToRIS = map[EntryType]string{
	TypeArticle:    "JOUR",
	TypeConference: "CONF",
	TypePreprint:   "UNPB",
	TypeBook:       "BOOK",
	TypeChapter:    "CHAP",
	TypeThesis:     "THES",
	TypeReport:     "RPRT",
	TypeWebpage:    "ELEC",
	TypeOther:      "GEN",
}

var risToEntryType = map[string]EntryType{
	"JOUR":   TypeArticle,
	"EJOUR":  TypeArticle,
	"MGZN":   TypeArticle,
	"NEWS":   TypeArticle,
	"CONF":   TypeConference,
	"CPAPER": TypeConference,
	"UNPB":   TypePreprint,
	"INPR":   TypePreprint,
	"BOOK":   TypeBook,
	"EDBOOK": TypeBook,
	"CHAP":   TypeChapter,
	"SECT":   TypeChapter,
	"THES":   TypeThesis,
	"RPRT":   TypeReport,
	"ELEC":   TypeWebpage,
	"ICOMM":  TypeWebpage,
	"WEB":    TypeWebpage,
	"GEN":    TypeOther,
}

// ExportRIS serializes entries in RIS format.
func ExportRIS(entries []Entry) ([]byte, error) {
	keys := resolveExportKeys(entries)
	var b bytes.Buffer
	for i, e := range entries {
		if i > 0 {
			b.WriteByte('\n')
		}
		writeRISEntry(&b, e, keys[i])
	}
	return b.Bytes(), nil
}

func writeRISEntry(b *bytes.Buffer, e Entry, key string) {
	writeTag := func(tag, val string) {
		val = sanitizeRISValue(val)
		if val == "" {
			return
		}
		fmt.Fprintf(b, "%s  - %s\n", tag, val)
	}

	risType, ok := entryTypeToRIS[e.EffectiveType()]
	if !ok {
		risType = "GEN"
	}
	writeTag("TY", risType)
	writeTag("ID", key)
	writeTag("TI", e.Title)

	for _, c := range e.CreatorsByRole(RoleAuthor) {
		writeTag("AU", c.DisplayName())
	}
	for _, c := range e.CreatorsByRole(RoleEditor) {
		writeTag("ED", c.DisplayName())
	}
	for _, c := range e.CreatorsByRole(RoleTranslator) {
		writeTag("TA", c.DisplayName())
	}

	year, month, day := parseISODate(e.Date)
	if e.Year > 0 {
		year = e.Year
	}
	if year > 0 {
		writeTag("PY", strconv.Itoa(year))
	}
	if month > 0 && year > 0 {
		if day > 0 {
			writeTag("DA", fmt.Sprintf("%04d/%02d/%02d", year, month, day))
		} else {
			writeTag("DA", fmt.Sprintf("%04d/%02d", year, month))
		}
	}

	switch e.EffectiveType() {
	case TypeArticle:
		writeTag("JF", e.Venue)
		writeTag("JA", e.VenueShort)
	case TypeThesis, TypeReport:
		// For thesis/report, Venue holds the school/institution.
		if e.Venue != "" {
			writeTag("PB", e.Venue)
			if e.Publisher != "" && e.Publisher != e.Venue {
				writeTag("T2", e.Publisher)
			}
		} else {
			writeTag("PB", e.Publisher)
		}
	default:
		writeTag("T2", e.Venue)
	}

	writeTag("VL", e.Volume)
	writeTag("IS", e.Issue)
	if sp, ep := splitPages(e.Pages); sp != "" {
		writeTag("SP", sp)
		writeTag("EP", ep)
	}
	if e.EffectiveType() != TypeThesis && e.EffectiveType() != TypeReport {
		writeTag("PB", e.Publisher)
	}
	writeTag("CY", e.extraString("address", "location"))
	writeTag("ET", e.extraString("edition"))
	writeTag("T3", e.extraString("series"))
	if isbn := e.extraString("isbn"); isbn != "" {
		writeTag("SN", isbn)
	} else if issn := e.extraString("issn"); issn != "" {
		writeTag("SN", issn)
	}
	writeTag("DO", e.DOI)
	if e.ArXivID != "" {
		writeTag("DB", "arXiv")
		writeTag("AN", "arXiv:"+e.ArXivID)
		writeTag("C2", e.extraString("primary_class", "primaryClass", "arxiv_primary_class"))
	} else if e.PMID != "" {
		writeTag("AN", "PMID:"+e.PMID)
	}
	if tt := e.extraString("thesis_type", "report_type"); tt != "" {
		writeTag("M3", tt)
	}
	writeTag("UR", e.URL)
	writeTag("LA", e.Language)
	for _, kw := range e.effectiveKeywords() {
		writeTag("KW", kw)
	}
	writeTag("N1", e.extraString("note"))
	writeTag("AB", e.Abstract)
	b.WriteString("ER  - \n")
}

func sanitizeRISValue(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return collapseSpaces(s)
}

func splitPages(pages string) (start, end string) {
	s := normalizePages(pages)
	if s == "" {
		return "", ""
	}
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		return strings.TrimSpace(s[:idx]), strings.TrimSpace(s[idx+1:])
	}
	return s, ""
}

// ParseRIS parses RIS records from r.
// Errors in individual records are collected in ImportResult.Errors without
// stopping subsequent records.
func ParseRIS(r io.Reader) (ImportResult, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return ImportResult{}, fmt.Errorf("read ris: %w", err)
	}
	return parseRISString(string(data))
}

type risTag struct {
	tag string
	val string
}

// ParseRISString parses RIS records from s.
func ParseRISString(s string) ImportResult {
	res, _ := parseRISString(s)
	return res
}

func parseRISString(s string) (ImportResult, error) {
	s = strings.TrimPrefix(s, "\xEF\xBB\xBF")
	var res ImportResult

	var curTags []risTag
	inRecord := false
	recordStartLine := 0
	recordIndex := 0
	reportedOrphan := false

	scanner := bufio.NewScanner(strings.NewReader(s))
	// Allow long abstracts/lines up to 1 MiB.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0

	finalizeRecord := func() {
		if len(curTags) == 0 {
			return
		}
		var ty string
		var key string
		for _, t := range curTags {
			if t.tag == "TY" {
				ty = strings.ToUpper(strings.TrimSpace(t.val))
			} else if t.tag == "ID" && key == "" {
				key = strings.TrimSpace(t.val)
			}
		}
		mappedType, ok := risToEntryType[ty]
		if !ok {
			res.Errors = append(res.Errors, ImportError{
				Index:   recordIndex,
				Line:    recordStartLine,
				Key:     key,
				Message: fmt.Sprintf("unknown RIS type %q", ty),
			})
			recordIndex++
			return
		}
		entry := buildEntryFromRISTags(mappedType, curTags)
		res.Entries = append(res.Entries, entry)
		recordIndex++
	}

	for scanner.Scan() {
		lineNo++
		line := strings.TrimRight(scanner.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}

		tag, val, isTag := parseRISLine(line)
		if isTag {
			reportedOrphan = false
			if tag == "TY" {
				if inRecord {
					res.Errors = append(res.Errors, ImportError{
						Index:   recordIndex,
						Line:    recordStartLine,
						Message: "unclosed RIS record before next TY",
					})
					recordIndex++
				}
				inRecord = true
				recordStartLine = lineNo
				curTags = []risTag{{tag: "TY", val: val}}
				continue
			}
			if !inRecord {
				res.Errors = append(res.Errors, ImportError{
					Index:   recordIndex,
					Line:    lineNo,
					Message: fmt.Sprintf("unexpected tag %q outside TY..ER record", tag),
				})
				reportedOrphan = true
				continue
			}
			if tag == "ER" {
				finalizeRecord()
				curTags = nil
				inRecord = false
				continue
			}
			curTags = append(curTags, risTag{tag: tag, val: val})
			continue
		}

		// Non-tag line: continuation inside a record, or orphaned line outside.
		if inRecord && len(curTags) > 0 {
			last := &curTags[len(curTags)-1]
			if last.val == "" {
				last.val = strings.TrimSpace(line)
			} else {
				last.val = last.val + " " + strings.TrimSpace(line)
			}
		} else if !reportedOrphan {
			res.Errors = append(res.Errors, ImportError{
				Index:   recordIndex,
				Line:    lineNo,
				Message: "unexpected content outside RIS record",
			})
			reportedOrphan = true
		}
	}

	if err := scanner.Err(); err != nil {
		res.Errors = append(res.Errors, ImportError{
			Index:   recordIndex,
			Line:    lineNo + 1,
			Message: fmt.Sprintf("scan RIS input: %v", err),
		})
		return res, fmt.Errorf("scan ris: %w", err)
	}

	if inRecord {
		res.Errors = append(res.Errors, ImportError{
			Index:   recordIndex,
			Line:    recordStartLine,
			Message: "unclosed RIS record at EOF (missing ER)",
		})
	}
	return res, nil
}

func parseRISLine(line string) (tag, val string, ok bool) {
	if len(line) < 5 {
		return "", "", false
	}
	if !isRISTagChar(line[0]) || !isRISTagChar(line[1]) {
		return "", "", false
	}
	tag = strings.ToUpper(line[:2])
	rest := line[2:]
	dashIdx := strings.IndexByte(rest, '-')
	if dashIdx < 1 || dashIdx > 3 {
		return "", "", false
	}
	for i := 0; i < dashIdx; i++ {
		if rest[i] != ' ' {
			return "", "", false
		}
	}
	afterDash := rest[dashIdx+1:]
	val = strings.TrimSpace(afterDash)
	return tag, val, true
}

func isRISTagChar(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func buildEntryFromRISTags(entryType EntryType, tags []risTag) Entry {
	e := Entry{Type: entryType}
	var sp, ep string
	var jf, jo, t2, pb string

	for _, item := range tags {
		tag := item.tag
		val := strings.TrimSpace(item.val)
		if val == "" {
			continue
		}
		switch tag {
		case "ID":
			if e.CitationKey == "" {
				e.CitationKey = val
			}
		case "TI", "T1":
			if e.Title == "" {
				e.Title = val
			}
		case "AU", "A1":
			e.Creators = append(e.Creators, parseRISName(val, RoleAuthor))
		case "ED", "A2":
			e.Creators = append(e.Creators, parseRISName(val, RoleEditor))
		case "TA":
			e.Creators = append(e.Creators, parseRISName(val, RoleTranslator))
		case "PY", "Y1":
			y, m, d := parseRISDate(val)
			if y > 0 && e.Year == 0 {
				e.Year = y
			}
			if e.Date == "" && y > 0 && m > 0 {
				e.Date = formatISODate(y, m, d)
			}
		case "DA":
			y, m, d := parseRISDate(val)
			if y > 0 {
				if e.Year == 0 {
					e.Year = y
				}
				e.Date = formatISODate(y, m, d)
			}
		case "JF":
			if jf == "" {
				jf = val
			}
		case "JO":
			if jo == "" {
				jo = val
			}
		case "JA", "J1", "J2":
			if e.VenueShort == "" {
				e.VenueShort = val
			}
		case "T2":
			if t2 == "" {
				t2 = val
			}
		case "T3":
			e.setExtra("series", val)
		case "VL":
			if e.Volume == "" {
				e.Volume = val
			}
		case "IS":
			if e.Issue == "" {
				e.Issue = val
			}
		case "SP":
			if sp == "" {
				sp = val
			}
		case "EP":
			if ep == "" {
				ep = val
			}
		case "PB":
			if pb == "" {
				pb = val
			}
		case "CY", "PP":
			e.setExtra("address", val)
		case "ET":
			e.setExtra("edition", val)
		case "SN":
			if e.Type == TypeBook || e.Type == TypeChapter {
				e.setExtra("isbn", val)
			} else {
				e.setExtra("issn", val)
			}
		case "DO":
			if e.DOI == "" {
				e.DOI = normalizeDOI(val)
			}
		case "AN":
			lower := strings.ToLower(val)
			if strings.HasPrefix(lower, "arxiv:") {
				id, ver := normalizeArXivID(val)
				e.ArXivID = id
				if ver != "" {
					e.setExtra("arxiv_version", ver)
				}
			} else if strings.HasPrefix(lower, "pmid:") {
				e.PMID = strings.TrimSpace(val[5:])
			}
		case "C2":
			if e.ArXivID != "" || e.Type == TypePreprint {
				e.setExtra("primary_class", val)
			}
		case "M3":
			if e.Type == TypeThesis {
				e.setExtra("thesis_type", val)
			} else if e.Type == TypeReport {
				e.setExtra("report_type", val)
			}
		case "UR", "L1", "L2":
			if e.URL == "" {
				e.URL = val
			}
		case "LA":
			if e.Language == "" {
				e.Language = val
			}
		case "KW":
			e.Keywords = append(e.Keywords, val)
		case "N1":
			e.setExtra("note", val)
		case "AB", "N2":
			if e.Abstract == "" {
				e.Abstract = val
			}
		}
	}

	if sp != "" && ep != "" {
		e.Pages = sp + "-" + ep
	} else if sp != "" {
		e.Pages = sp
	}

	switch e.Type {
	case TypeThesis, TypeReport:
		if pb != "" {
			e.Venue = pb
		} else if t2 != "" {
			e.Venue = t2
		}
		if t2 != "" && t2 != e.Venue {
			e.Publisher = t2
		}
	default:
		switch {
		case jf != "":
			e.Venue = jf
		case jo != "":
			e.Venue = jo
		case t2 != "":
			e.Venue = t2
		}
		e.Publisher = pb
	}

	return e
}

func parseRISDate(s string) (year, month, day int) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, 0
	}
	// Strip trailing RIS slashes like "2020/05/12/" or "2020///".
	parts := strings.Split(s, "/")
	if len(parts) == 1 && strings.Contains(s, "-") {
		parts = strings.Split(s, "-")
	}
	if len(parts) >= 1 && len(parts[0]) >= 4 {
		if y, err := strconv.Atoi(parts[0][:4]); err == nil && y > 0 {
			year = y
		}
	}
	if len(parts) >= 2 && parts[1] != "" {
		if m, err := strconv.Atoi(parts[1]); err == nil && m >= 1 && m <= 12 {
			month = m
		}
	}
	if len(parts) >= 3 && parts[2] != "" {
		dStr := parts[2]
		if len(dStr) > 2 {
			dStr = dStr[:2]
		}
		if d, err := strconv.Atoi(dStr); err == nil && d >= 1 && d <= 31 {
			day = d
		}
	}
	return year, month, day
}

func parseRISName(s string, role Role) Creator {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, ','); idx >= 0 {
		family := strings.TrimSpace(s[:idx])
		given := strings.TrimSpace(s[idx+1:])
		if second := strings.IndexByte(given, ','); second >= 0 {
			// Handle "Family, Given, Suffix" or "Family, Suffix, Given" -> keep rest in given.
			given = strings.TrimSpace(given)
		}
		return Creator{Family: family, Given: given, Role: role}
	}
	return Creator{Literal: s, Role: role}
}
