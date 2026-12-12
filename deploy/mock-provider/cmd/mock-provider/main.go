// Command mock-provider runs the local OpenAI-compatible chat fixture.
package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	mockprovider "github.com/reireirei/yabanin/deploy/mock-provider"
)

func main() {
	if err := run(os.Getenv("MOCK_PROVIDER_PORT")); err != nil {
		log.Fatal(err)
	}
}

func run(port string) error {
	if port == "" {
		port = "8081"
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return errors.New("MOCK_PROVIDER_PORT must be a port from 1 to 65535")
	}

	addr := fmt.Sprintf(":%d", number)
	if os.Getenv("MOCK_PROVIDER_LOOPBACK") == "1" {
		addr = "127.0.0.1" + addr
	}
	server := &http.Server{
		Addr:              addr,
		Handler:           mockprovider.NewHandler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("mock-provider listening on port %d", number)
	if err := server.ListenAndServe(); err != nil {
		return fmt.Errorf("server failed: %w", err)
	}
	return nil
}
