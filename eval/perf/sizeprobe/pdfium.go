//go:build probe_pdfium

package main

import (
	"context"
	"fmt"
	"os"

	"github.com/signalridge/armari/internal/domain/pdftext"
)

func main() {
	pdftext.MaybeRunWorker()
	ext, err := pdftext.NewPDFiumExtractor(context.Background())
	if err != nil {
		fmt.Println("err:", err)
		return
	}
	defer ext.Close()
	if len(os.Args) > 1 {
		pages, err := ext.ExtractPages(context.Background(), os.Args[1], 1)
		fmt.Println(len(pages), err)
		return
	}
	fmt.Println("probe: pdfium")
}
