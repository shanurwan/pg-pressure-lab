package main

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shanurwan/pg-pressure-lab/standin-drill/internal/fast"
)

const schema = `
create table if not exists accounts (
  token   text primary key,
  actual  bigint not null,
  blocked bigint not null
);
create table if not exists messages (
  id    bigserial primary key,
  token text not null,
  tid   text not null,
  rid   text not null,
  de39  text not null
);
create index if not exists messages_rid on messages (token, rid);
create index if not exists messages_tid on messages (tid);
create table if not exists postings (
  id     bigserial primary key,
  token  text not null,
  tid    text not null,
  amount bigint not null
);`

var errNoAccount = errors.New("unknown token")

type Store struct {
	pool   *pgxpool.Pool
	mode   Mode
	noLock bool // set only by the test that shows why the lock is needed
}

// OpenStore keeps each issuer in its own Postgres schema, so several can share a database.
func OpenStore(ctx context.Context, url, name string, mode Mode) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	ident := pgx.Identifier{name}.Sanitize()
	cfg.ConnConfig.RuntimeParams["search_path"] = ident
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if _, err := pool.Exec(ctx, "create schema if not exists "+ident); err != nil {
		pool.Close()
		return nil, err
	}
	if _, err := pool.Exec(ctx, schema); err != nil {
		pool.Close()
		return nil, err
	}
	return &Store{pool: pool, mode: mode}, nil
}

func (s *Store) Close() { s.pool.Close() }

// Handle books one message and returns the answer with the account after it.
// The account row is locked first, so messages for one card are handled one at a time.
func (s *Store) Handle(ctx context.Context, r fast.Request) (de39 string, acc fast.Account, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		acc = fast.Account{Token: r.Token}
		read := `select actual, blocked from accounts where token=$1`
		if !s.noLock {
			read += ` for update`
		}
		err := tx.QueryRow(ctx, read, r.Token).Scan(&acc.Actual, &acc.Blocked)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoAccount
		}
		if err != nil {
			return err
		}
		var effect fast.Cents
		if r.MessageType == fast.Auth {
			de39, effect, err = s.auth(ctx, tx, r, acc)
		} else {
			de39, effect, err = s.advice(ctx, tx, r)
		}
		if err != nil || effect == 0 {
			return err
		}
		acc.Blocked += effect
		if _, err := tx.Exec(ctx, `update accounts set blocked=$2 where token=$1`, r.Token, acc.Blocked); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `insert into postings (token, tid, amount) values ($1,$2,$3)`, r.Token, r.TID, effect)
		return err
	})
	return de39, acc, err
}

func (s *Store) auth(ctx context.Context, tx pgx.Tx, r fast.Request, acc fast.Account) (string, fast.Cents, error) {
	before, err := s.seen(ctx, tx, r.Token, r.TID, r.RID)
	if err != nil {
		return "", 0, err
	}
	if before != "" {
		return before, 0, nil
	}
	if acc.Actual-acc.Blocked < r.Amount {
		return fast.Insufficient, 0, s.remember(ctx, tx, r, r.RID, fast.Insufficient)
	}
	return fast.Approved, r.Amount, s.remember(ctx, tx, r, r.RID, fast.Approved)
}

func (s *Store) advice(ctx context.Context, tx pgx.Tx, r fast.Request) (string, fast.Cents, error) {
	if s.mode != TIDOnly {
		repeat, err := s.seen(ctx, tx, r.Token, r.TID, r.RID)
		if err != nil {
			return "", 0, err
		}
		if repeat != "" {
			return fast.Approved, 0, nil
		}
	}
	original, err := s.seen(ctx, tx, r.Token, r.TID, r.OriginalRID)
	if err != nil {
		return "", 0, err
	}
	if err := s.remember(ctx, tx, r, r.RID, r.Decision); err != nil {
		return "", 0, err
	}
	if s.mode == FinalOutcome {
		// Record the outcome under the original's RID. If the original is still on its
		// way, it is answered from here when it lands. If it was answered differently,
		// the network's answer replaces ours.
		if original == "" {
			err = s.remember(ctx, tx, r, r.OriginalRID, r.Decision)
		} else {
			_, err = tx.Exec(ctx, `update messages set de39=$3 where token=$1 and rid=$2`, r.Token, r.OriginalRID, r.Decision)
		}
		if err != nil {
			return "", 0, err
		}
	}
	return fast.Approved, adviceEffect(s.mode, original, r.Decision, r.Amount), nil
}

// seen returns the DE39 recorded for a message, or "" if this mode does not recognise it.
func (s *Store) seen(ctx context.Context, tx pgx.Tx, token, tid, rid string) (string, error) {
	var row pgx.Row
	switch s.mode {
	case None:
		return "", nil
	case TIDOnly:
		row = tx.QueryRow(ctx, `select de39 from messages where tid=$1 order by id limit 1`, tid)
	default:
		row = tx.QueryRow(ctx, `select de39 from messages where token=$1 and rid=$2 order by id limit 1`, token, rid)
	}
	var de39 string
	err := row.Scan(&de39)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return de39, err
}

func (s *Store) remember(ctx context.Context, tx pgx.Tx, r fast.Request, rid, de39 string) error {
	_, err := tx.Exec(ctx, `insert into messages (token, tid, rid, de39) values ($1,$2,$3,$4)`, r.Token, r.TID, rid, de39)
	return err
}

func (s *Store) Reset(ctx context.Context, accounts []fast.Account) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `truncate accounts, messages, postings`); err != nil {
			return err
		}
		_, err := tx.CopyFrom(ctx, pgx.Identifier{"accounts"}, []string{"token", "actual", "blocked"},
			pgx.CopyFromSlice(len(accounts), func(i int) ([]any, error) {
				a := accounts[i]
				return []any{a.Token, int64(a.Actual), int64(a.Blocked)}, nil
			}))
		return err
	})
}

// State reads accounts and postings from one snapshot.
func (s *Store) State(ctx context.Context) (fast.State, error) {
	st := fast.State{}
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select token, actual, blocked from accounts order by token`)
		if err != nil {
			return err
		}
		if st.Accounts, err = pgx.CollectRows(rows, pgx.RowToStructByPos[fast.Account]); err != nil {
			return err
		}
		if rows, err = tx.Query(ctx, `select token, tid, amount from postings order by id`); err != nil {
			return err
		}
		st.Postings, err = pgx.CollectRows(rows, pgx.RowToStructByPos[fast.Posting])
		return err
	})
	return st, err
}
