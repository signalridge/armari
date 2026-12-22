package cite

import (
	"bufio"
	"fmt"
	"strings"
)

// referTypeToRIS maps EndNote reference type names (the value of %0) to RIS types.
var referTypeToRIS = map[string]string{
	"journal article":        "JOUR",
	"electronic article":     "EJOUR",
	"magazine article":       "MGZN",
	"newspaper article":      "NEWS",
	"conference paper":       "CONF",
	"conference proceedings": "CONF",
	"unpublished work":       "UNPB",
	"manuscript":             "UNPB",
	"preprint":               "UNPB",
	"book":                   "BOOK",
	"edited book":            "EDBOOK",
	"electronic book":        "BOOK",
	"book section":           "CHAP",
	"thesis":                 "THES",
	"report":                 "RPRT",
	"government document":    "RPRT",
	"dataset":                "DATA",
	"online database":        "DATA",
	"computer program":       "COMP",
	"web page":               "ELEC",
	"blog":                   "ELEC",
}

// referTagToRIS maps EndNote tags with a direct RIS counterpart. %P (pages) and
// %K (keywords, one per line) need their own handling.
var referTagToRIS = map[byte]string{
	'A': "AU",
	'E': "ED",
	'?': "TA",
	'T': "TI",
	'J': "JF",
	'B': "T2",
	'S': "T3",
	'D': "PY",
	'V': "VL",
	'N': "IS",
	'I': "PB",
	'C': "CY",
	'7': "ET",
	'@': "SN",
	'R': "DO",
	'U': "UR",
	'G': "LA",
	'X': "AB",
	'Z': "N1",
	'F': "ID",
	'9': "M3",
	'M': "AN",
}

// ParseReferString parses EndNote tagged records ("%0 Journal Article"), the
// format behind the "EndNote" download of Google Scholar and most publishers and
// the usual content of .enw files.
func ParseReferString(s string) ImportResult {
	s = strings.TrimPrefix(s, "\xEF\xBB\xBF")
	var res ImportResult
	var tags []risTag
	var lastTag byte
	entryType := TypeOther
	recordIndex, startLine, lineNo := 0, 0, 0

	finish := func() {
		if len(tags) == 0 {
			return
		}
		entry := buildEntryFromRISTags(entryType, tags)
		if strings.TrimSpace(entry.Title) == "" {
			res.Errors = append(res.Errors, ImportError{
				Index:   recordIndex,
				Line:    startLine,
				Key:     entry.CitationKey,
				Message: "EndNote record has no title (%T)",
			})
		} else {
			res.Entries = append(res.Entries, entry)
		}
		recordIndex++
		tags, lastTag, entryType = nil, 0, TypeOther
	}
	add := func(tag byte, val string) {
		switch {
		case tag == 'P':
			start, end := splitPages(val)
			tags = append(tags, risTag{tag: "SP", val: start}, risTag{tag: "EP", val: end})
		case tag == 'K':
			tags = append(tags, risTag{tag: "KW", val: val})
		case referTagToRIS[tag] != "":
			tags = append(tags, risTag{tag: referTagToRIS[tag], val: val})
		default:
			lastTag = 0 // unsupported tag: also skip its continuation lines
		}
	}

	scanner := bufio.NewScanner(strings.NewReader(s))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if len(line) >= 2 && line[0] == '%' && (len(line) == 2 || line[2] == ' ' || line[2] == '\t') {
			val := strings.TrimSpace(line[2:])
			if line[1] == '0' {
				finish()
				startLine = lineNo
				risType := referTypeToRIS[strings.ToLower(val)]
				if mapped, ok := risToEntryType[risType]; ok {
					entryType = mapped
				}
				tags = []risTag{{tag: "TY", val: risType}}
				continue
			}
			if len(tags) == 0 {
				startLine = lineNo
			}
			lastTag = line[1]
			add(lastTag, val)
			continue
		}
		switch {
		case lastTag == 'K':
			add('K', line)
		case lastTag != 0 && len(tags) > 0:
			last := &tags[len(tags)-1]
			last.val = strings.TrimSpace(last.val + " " + line)
		case len(tags) == 0:
			res.Errors = append(res.Errors, ImportError{
				Index:   recordIndex,
				Line:    lineNo,
				Message: "unexpected content outside EndNote record",
			})
			recordIndex++
		}
	}
	finish()
	if err := scanner.Err(); err != nil {
		res.Errors = append(res.Errors, ImportError{
			Index:   recordIndex,
			Line:    lineNo + 1,
			Message: fmt.Sprintf("scan EndNote input: %v", err),
		})
	}
	return res
}
