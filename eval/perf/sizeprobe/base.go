//go:build !probe_ledongthuc && !probe_pdfium

package main

import "fmt"

func main() {
	fmt.Println("probe: base")
}
