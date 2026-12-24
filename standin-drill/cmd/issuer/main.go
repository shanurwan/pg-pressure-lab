// Command issuer is a small issuer backend on Postgres, used as the system under
// test. Its -mode flag selects one of four ways to handle resends and advices.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/shanurwan/pg-pressure-lab/standin-drill/internal/fast"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	db := flag.String("db", os.Getenv("DATABASE_URL"), "Postgres URL")
	mode := flag.String("mode", string(FinalOutcome), "none | tid-only | skip-if-processed | final-outcome")
	name := flag.String("schema", "issuer", "Postgres schema to use")
	positive := flag.Bool("blocked-positive", false, "list held funds as a positive number, the wrong sign for this message")
	flag.Parse()
	if !validMode(Mode(*mode)) {
		slog.Error("unknown mode", "mode", *mode)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store, err := OpenStore(ctx, *db, *name, Mode(*mode))
	if err != nil {
		slog.Error("database", "err", err)
		os.Exit(1)
	}
	defer store.Close()
	srv := &http.Server{Addr: *addr, Handler: Handler(store, *positive), ReadHeaderTimeout: 5 * time.Second}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()
	slog.Info("issuer listening", "addr", *addr, "mode", *mode)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("serve", "err", err)
		os.Exit(1)
	}
	<-closed // let replies in flight finish
}

// Handler serves the card messages on /fast, and the drill's reset and state hooks.
func Handler(s *Store, blockedPositive bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("POST /fast", func(w http.ResponseWriter, req *http.Request) {
		var m fast.Request
		if err := json.NewDecoder(req.Body).Decode(&m); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if m.MessageType != fast.Auth && m.MessageType != fast.Advice {
			http.Error(w, "unsupported Message_Type", http.StatusBadRequest)
			return
		}
		if m.MessageType == fast.Advice && (m.OriginalRID == "" || m.Decision == "") {
			http.Error(w, "an advice needs Original_RID and Processor_Decision_Code", http.StatusBadRequest)
			return
		}
		// Finish the booking even if the caller has stopped waiting. Cancelling here
		// would also make pgx close the connection, just when connections are short:
		// the loop measured in this repository's batch drill.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), 10*time.Second)
		defer cancel()
		de39, acc, err := s.Handle(ctx, m)
		if err != nil {
			fail(w, err)
			return
		}
		blocked := -acc.Blocked
		if blockedPositive {
			blocked = acc.Blocked
		}
		reply(w, fast.Response{TID: m.TID, RID: m.RID, DE39: de39, Shadow: &fast.Shadow{
			Balances: []fast.Balance{{Actual: acc.Actual, Blocked: blocked, Currency: "840"}}}})
	})
	mux.HandleFunc("POST /drill/reset", func(w http.ResponseWriter, req *http.Request) {
		var a []fast.Account
		if err := json.NewDecoder(req.Body).Decode(&a); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := s.Reset(req.Context(), a); err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /drill/state", func(w http.ResponseWriter, req *http.Request) {
		st, err := s.State(req.Context())
		if err != nil {
			fail(w, err)
			return
		}
		reply(w, st)
	})
	return mux
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	if errors.Is(err, errNoAccount) {
		code = http.StatusNotFound
	}
	http.Error(w, err.Error(), code)
}
