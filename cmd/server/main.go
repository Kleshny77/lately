package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"lately/internal/accounts"
	"lately/internal/httpapi"
	"lately/internal/nutrition"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	databaseURL := os.Getenv("DAILY_DATABASE_URL")
	if databaseURL == "" {
		return errors.New("set DAILY_DATABASE_URL")
	}
	addr := os.Getenv("DAILY_HTTP_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("DAILY_HTTP_ADDR must be a loopback address with a port")
	}
	mcpHash, err := localMCPReadHash(os.Getenv("DAILY_AUTH_MODE"), os.Getenv("DAILY_MCP_READ_TOKEN_SHA256"))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	verifier, devAccount, err := accountVerifier(ctx)
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return errors.New("invalid database configuration")
	}
	defer pool.Close()
	store := nutrition.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		return errors.New("could not connect to or migrate the development database")
	}
	if devAccount != "" {
		if err := store.EnsureAccount(ctx, devAccount); err != nil {
			return errors.New("could not prepare the development account")
		}
	}
	mux := http.NewServeMux()
	mux.Handle("/", httpapi.NewHandler(store, accounts.NewService(pool, verifier, devAccount)))
	if mcpHash != nil {
		mux.Handle("/mcp", httpapi.NewMealMCPHandler(store, devAccount, *mcpHash))
	}
	server := &http.Server{
		Handler: mux,

		// The local API handles small JSON requests. Bound the time it can
		// spend reading a request, writing a reply or waiting for the next one.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       time.Minute,
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	stop, release := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer release()
	shutdown := make(chan error, 1)
	go func() {
		<-stop.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdown <- server.Shutdown(ctx)
	}()
	log.Printf("API listening on %s", listener.Addr())
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return <-shutdown
	}
	return err
}

func localMCPReadHash(authMode, encoded string) (*[sha256.Size]byte, error) {
	if encoded == "" {
		return nil, nil
	}
	if authMode != "development" {
		return nil, errors.New("DAILY_MCP_READ_TOKEN_SHA256 requires development authentication")
	}
	var hash [sha256.Size]byte
	if len(encoded) != 2*len(hash) {
		return nil, errors.New("DAILY_MCP_READ_TOKEN_SHA256 must be a 64-character hex digest")
	}
	if _, err := hex.Decode(hash[:], []byte(encoded)); err != nil {
		return nil, errors.New("DAILY_MCP_READ_TOKEN_SHA256 must be a 64-character hex digest")
	}
	return &hash, nil
}

func accountVerifier(ctx context.Context) (accounts.Verifier, string, error) {
	devToken := os.Getenv("DAILY_DEV_TOKEN")
	issuer := os.Getenv("DAILY_OIDC_ISSUER")
	clientID := os.Getenv("DAILY_OIDC_CLIENT_ID")
	switch os.Getenv("DAILY_AUTH_MODE") {
	case "development":
		if issuer != "" || clientID != "" {
			return nil, "", errors.New("remove the OIDC settings when using development authentication")
		}
		verifier, err := accounts.NewDevVerifier(devToken)
		return verifier, "local-development", err
	case "oidc":
		if devToken != "" {
			return nil, "", errors.New("remove DAILY_DEV_TOKEN when using OIDC authentication")
		}
		verifier, err := accounts.NewOIDCVerifier(ctx, issuer, clientID)
		return verifier, "", err
	default:
		return nil, "", errors.New("set DAILY_AUTH_MODE to development or oidc")
	}
}
