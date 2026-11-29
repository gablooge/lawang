package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/gablooge/lawang/internal/store"
)

// DefaultSweepEvery is how often a sweep is attempted when SweepOptions.Every is zero.
const DefaultSweepEvery = time.Minute

// SweepOptions configure a Sweeper. Every field has a default.
type SweepOptions struct {
	// Every is the sweep's own ticker: how often this replica tries to run it. Zero means
	// DefaultSweepEvery. Every replica ticks, and the one that takes the lock runs the pass.
	Every time.Duration
	// LockCheck is how often the held lock is checked while a pass runs. Zero means
	// store.DefaultSweepLockCheck.
	LockCheck time.Duration
	// Logger is where the sweeper writes. Zero means slog.Default.
	Logger *slog.Logger
}

// Sweeper runs one cluster-wide sweep (architecture section 9): on a ticker of its own, separate
// from the drain and from every other sweep, and on exactly one replica at a time, elected by a
// Postgres advisory lock that a crashed holder releases by dying (store.WithSweepLock).
//
// A pass is all-or-nothing about the lock and nothing else. A replica that does not get the lock
// skips its turn and tries again at the next tick, so whichever replica is alive runs the sweep
// and none has to be designated. A pass that fails is logged and the next tick tries again.
type Sweeper struct {
	db    *store.DB
	name  string
	lock  store.SweepLock
	pass  func(context.Context, *store.Session) error
	every time.Duration
	check time.Duration
	log   *slog.Logger
}

// NewSweeper returns a Sweeper that runs pass under lock. name is for the log only. pass is handed
// the session the lock is held on, so that it can take a connection's lock on it as well.
func NewSweeper(db *store.DB, name string, lock store.SweepLock, pass func(context.Context, *store.Session) error, opts SweepOptions) (*Sweeper, error) {
	if db == nil || pass == nil || name == "" {
		return nil, errors.New("worker: a sweeper needs a database, a name and a pass")
	}
	if opts.Every < 0 || opts.LockCheck < 0 {
		return nil, errors.New("worker: a sweep's interval and lock check cannot be negative")
	}
	setDefault(&opts.Every, DefaultSweepEvery)
	setDefault(&opts.LockCheck, store.DefaultSweepLockCheck)
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Sweeper{
		db: db, name: name, lock: lock, pass: pass,
		every: opts.Every, check: opts.LockCheck,
		log: opts.Logger.With("sweep", name),
	}, nil
}

// Once runs one pass if this replica can take the lock, and reports whether it did. A lock another
// replica holds is (false, nil).
//
// A panic in the pass is recovered and returned as an error, so that it does not take the worker
// down with it, and the lock is released all the same.
func (s *Sweeper) Once(ctx context.Context) (ran bool, err error) {
	return s.db.WithSweepLock(ctx, s.lock, s.check, func(ctx context.Context, session *store.Session) (err error) {
		defer func() {
			if r := recover(); r != nil {
				// The value and not the stack: a stack is where a secret in an argument is printed.
				err = fmt.Errorf("worker: the %s sweep panicked: %v", s.name, r)
			}
		}()
		return s.pass(ctx, session)
	})
}

// Run tries the sweep at once and then at every tick, until ctx is done. It returns nil when ctx
// is done: a sweep that fails is logged and tried again, and never stops the worker.
func (s *Sweeper) Run(ctx context.Context) error {
	ticker := time.NewTicker(s.every)
	defer ticker.Stop()
	s.log.Info("sweep started", "every", s.every.String())
	defer s.log.Info("sweep stopped")
	for {
		ran, err := s.Once(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			// A lost lock is said as itself, because it is the one failure an operator reads
			// differently: another replica may have run part of this pass too.
			if errors.Is(err, store.ErrSweepLockLost) {
				s.log.Warn("the sweep lock was lost during a pass, which stopped early", "error", err)
			} else {
				s.log.Error("the sweep failed", "error", err)
			}
		case ran:
			s.log.Debug("the sweep ran")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
