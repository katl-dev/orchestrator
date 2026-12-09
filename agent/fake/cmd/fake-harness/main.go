package main

import (
	"bufio"
	"errors"
	"flag"
	"io"
	"log"
	"os"
	"time"
)

func main() {
	flag.Bool("web", false, "record whether the attempt gets web tools")
	pauseAfter := flag.Int("pause-after", 0, "pause after copying this many lines")
	release := flag.String("release", "", "file whose existence releases playback")
	flag.Parse()

	input := bufio.NewReader(os.Stdin)
	if *release != "" {
		for range *pauseAfter {
			line, err := input.ReadBytes('\n')
			if _, writeErr := os.Stdout.Write(line); writeErr != nil {
				log.Fatal(writeErr)
			}
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				log.Fatal(err)
			}
		}
		for {
			_, err := os.Stat(*release)
			if err == nil {
				break
			}
			if !errors.Is(err, os.ErrNotExist) {
				log.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	if _, err := io.Copy(os.Stdout, input); err != nil {
		log.Fatal(err)
	}
}
