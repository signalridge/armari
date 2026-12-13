// Command v1 generates a ~500 MiB, multi-thousand-page valid PDF for V1
// range-loading verification (spec.md §4, §7.1).
package main

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"os"
	"strings"
)

func main() {
	outPath := flag.String("out", "/tmp/armari-v1-500mb.pdf", "output PDF path")
	pages := flag.Int("pages", 3000, "number of pages")
	targetMB := flag.Int("mb", 500, "approximate target size in MiB")
	flag.Parse()

	if err := generatePDF(*outPath, *pages, int64(*targetMB)<<20); err != nil {
		fmt.Fprintln(os.Stderr, "v1:", err)
		os.Exit(1)
	}
}

func generatePDF(path string, numPages int, targetBytes int64) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	bw := bufio.NewWriterSize(f, 1<<20)
	var offset int64
	writeStr := func(s string) error {
		n, err := bw.WriteString(s)
		offset += int64(n)
		return err
	}
	writeBytes := func(b []byte) error {
		n, err := bw.Write(b)
		offset += int64(n)
		return err
	}

	// Header with binary comment line per PDF 1.7 recommendation.
	if err := writeBytes([]byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")); err != nil {
		return err
	}

	// Object numbering:
	// 1: Catalog
	// 2: Root Pages (balanced with intermediate Kids nodes)
	// 3: Font (Helvetica)
	// 4 .. 4+numGroups-1: Intermediate /Pages nodes (50 pages per group)
	// next numPages: Page objects
	// next numPages: Content stream objects
	const groupSize = 50
	numGroups := (numPages + groupSize - 1) / groupSize
	firstGroupID := 4
	firstPageID := firstGroupID + numGroups
	firstContentID := firstPageID + numPages
	totalObjs := firstContentID + numPages

	offsets := make([]int64, totalObjs)

	// 1: Catalog
	offsets[1] = offset
	if err := writeStr("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n"); err != nil {
		return err
	}

	// 2: Root Pages
	var kidsBuf strings.Builder
	for g := range numGroups {
		if g > 0 {
			kidsBuf.WriteByte(' ')
		}
		fmt.Fprintf(&kidsBuf, "%d 0 R", firstGroupID+g)
	}
	offsets[2] = offset
	if err := writeStr(fmt.Sprintf("2 0 obj\n<< /Type /Pages /Kids [ %s ] /Count %d >>\nendobj\n", kidsBuf.String(), numPages)); err != nil {
		return err
	}

	// 3: Font
	offsets[3] = offset
	if err := writeStr("3 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n"); err != nil {
		return err
	}

	// Intermediate /Pages nodes
	for g := range numGroups {
		id := firstGroupID + g
		startPage := g * groupSize
		endPage := min(startPage+groupSize, numPages)
		var pageKids strings.Builder
		for p := startPage; p < endPage; p++ {
			if p > startPage {
				pageKids.WriteByte(' ')
			}
			fmt.Fprintf(&pageKids, "%d 0 R", firstPageID+p)
		}
		offsets[id] = offset
		if err := writeStr(fmt.Sprintf("%d 0 obj\n<< /Type /Pages /Parent 2 0 R /Kids [ %s ] /Count %d >>\nendobj\n",
			id, pageKids.String(), endPage-startPage)); err != nil {
			return err
		}
	}

	// Page objects
	for p := range numPages {
		pageID := firstPageID + p
		parentID := firstGroupID + (p / groupSize)
		contentID := firstContentID + p
		offsets[pageID] = offset
		if err := writeStr(fmt.Sprintf(
			"%d 0 obj\n<< /Type /Page /Parent %d 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>\nendobj\n",
			pageID, parentID, contentID)); err != nil {
			return err
		}
	}

	// Content stream padding block so total file hits ~targetBytes.
	perPageStream := max(int(targetBytes/int64(numPages))-180, 256)
	padLine := bytes.Repeat([]byte("% armari-v1-range-eval-padding-0123456789abcdef0123456789abcdef0123456789abcdef\n"), (perPageStream/80)+1)
	if len(padLine) > perPageStream {
		padLine = padLine[:perPageStream]
		padLine[len(padLine)-1] = '\n'
	}

	for p := range numPages {
		contentID := firstContentID + p
		header := fmt.Sprintf("BT\n/F1 18 Tf\n72 720 Td\n(Armari V1 Range Evaluation - Page %d of %d) Tj\n0 -28 Td\n/F1 12 Tf\n(Testing partial range loading with PDFDataRangeTransport.) Tj\nET\n", p+1, numPages)
		streamLen := len(header) + len(padLine)
		offsets[contentID] = offset
		if err := writeStr(fmt.Sprintf("%d 0 obj\n<< /Length %d >>\nstream\n%s", contentID, streamLen, header)); err != nil {
			return err
		}
		if err := writeBytes(padLine); err != nil {
			return err
		}
		if err := writeStr("\nendstream\nendobj\n"); err != nil {
			return err
		}
	}

	xrefOffset := offset
	if err := writeStr(fmt.Sprintf("xref\n0 %d\n0000000000 65535 f \n", totalObjs)); err != nil {
		return err
	}
	for id := 1; id < totalObjs; id++ {
		if err := writeStr(fmt.Sprintf("%010d 00000 n \n", offsets[id])); err != nil {
			return err
		}
	}
	if err := writeStr(fmt.Sprintf("trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", totalObjs, xrefOffset)); err != nil {
		return err
	}

	if err := bw.Flush(); err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	fmt.Printf("generated %s: %d pages, %.2f MiB (%d bytes)\n",
		path, numPages, float64(info.Size())/(1024*1024), info.Size())
	return nil
}
