// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Command lab-hello shows that a program gets into the VM of nix/lab and is restarted there. It goes
// when the first real program is in nix/lab/programs.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

func main() {
	host := flag.String("host", "", "the host it runs on")
	dir := flag.String("dir", "", "its directory, which stays between starts")
	flag.Parse()

	starts := filepath.Join(*dir, "starts")
	before, _ := os.ReadFile(starts)
	if err := os.WriteFile(starts, append(before, '.'), 0o600); err != nil {
		log.Fatal(err)
	}
	log.Printf("hello from %s, start %d", *host, len(before)+1)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	<-ctx.Done()
}
