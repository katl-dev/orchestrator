package main

import (
	"flag"
	"io"
	"log"
	"os"
)

func main() {
	flag.Bool("web", false, "record whether the attempt gets web tools")
	flag.Parse()

	if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
		log.Fatal(err)
	}
}
