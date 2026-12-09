// replay-harness records successive invocations and plays recorded JSONL.
package main

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
)

func main() {
	dir := os.Getenv("SETER_REPLAY_DIR")
	if dir == "" {
		log.Fatal("SETER_REPLAY_DIR is required")
	}
	for i := 1; ; i++ {
		base := filepath.Join(dir, strconv.Itoa(i))
		// Each invocation reserves its own number, even if it fails to replay.
		argv, err := os.OpenFile(base+".argv.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			log.Fatal(err)
		}
		if err := errors.Join(json.NewEncoder(argv).Encode(os.Args[1:]), argv.Close()); err != nil {
			log.Fatal(err)
		}

		input, err := io.ReadAll(os.Stdin)
		if err != nil {
			log.Fatal(err)
		}
		if err := os.WriteFile(base+".stdin", input, 0o600); err != nil {
			log.Fatal(err)
		}
		stream, err := os.Open(base + ".jsonl")
		if err != nil {
			log.Fatal(err)
		}
		_, err = io.Copy(os.Stdout, stream)
		if err := errors.Join(err, stream.Close()); err != nil {
			log.Fatal(err)
		}
		return
	}
}
