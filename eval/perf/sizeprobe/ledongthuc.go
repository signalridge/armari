//go:build probe_ledongthuc

package main

import (
	"context"
	"fmt"
	"os"

	"github.com/signalridge/armari/internal/domain/pdftext"
)

func main() {
	ext := pdftext.NewLedongthucExtractor()
	if len(os.Args) > 1 {
		pages, err := ext.ExtractPages(context.Background(), os.Args[1], 1)
		fmt.Println(len(pages), err)
		return
	}
	fmt.Println("probe: ledongthuc")
}
