package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"daily-life/internal/httpapi"
	"daily-life/internal/nutrition"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	databaseURL := os.Getenv("DAILY_DATABASE_URL")
	token := os.Getenv("DAILY_DEV_TOKEN")
	if databaseURL == "" || len(token) < 24 {
		return errors.New("set DAILY_DATABASE_URL and a DAILY_DEV_TOKEN of at least 24 characters")
	}
	addr := os.Getenv("DAILY_HTTP_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("DAILY_HTTP_ADDR must be a loopback address with a port")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return errors.New("invalid database configuration")
	}
	defer pool.Close()
	store := nutrition.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		return errors.New("could not connect to or migrate the development database")
	}
	const account = "local-development"
	if err := store.EnsureAccount(ctx, account); err != nil {
		return errors.New("could not prepare the development account")
	}
	server := &http.Server{
		Handler: httpapi.NewDevHandler(store, account, token),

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
	log.Printf("Development API listening on %s", listener.Addr())
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return <-shutdown
	}
	return err
}
