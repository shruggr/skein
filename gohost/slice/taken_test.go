package slice

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/broadcast"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/testsupport/arctest"
)

// waitTaken: svc.WaitTaken(tx) started now (its hold registered before the submit that follows); the
// answer on the channel.
type takenAnswer struct {
	out broadcast.Taken
	err error
}

func waitTaken(ctx context.Context, t *testing.T, svc *broadcast.Service, tx *transaction.Transaction) <-chan takenAnswer {
	t.Helper()
	ch := make(chan takenAnswer, 1)
	go func() {
		out, err := svc.WaitTaken(ctx, hexID(tx))
		ch <- takenAnswer{out, err}
	}()
	eventually(t, time.Minute, "the hold on "+hexID(tx), func() bool { return svc.Held(hexID(tx)) == 1 })
	return ch
}

func takenOf(t *testing.T, ch <-chan takenAnswer) takenAnswer {
	t.Helper()
	select {
	case a := <-ch:
		return a
	case <-time.After(time.Minute):
		t.Fatal("no answer within a minute")
		return takenAnswer{}
	}
}

// H4: a wait on this host's broadcast of a transaction. Accepted by the (stand-in) Arc → taken;
// refused as invalid → the refusal and its word; asked again once known → answered at once (from the
// row, then from the node's fact); a broadcaster that never takes it and the caller gone → the wait
// ends with the caller's error and nothing is kept.
func TestBroadcastTaken(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := prepare(t, b, opts{})
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{})
		e.start()
		e.startBroadcast(svc)
		e.overlays("ov1")
		ctx := context.Background()
		f := e.fund(4)

		good := e.token(f, 0)
		ch := waitTaken(ctx, t, svc, good)
		if r := e.submit("ov1", e.beef(good)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
		if got := takenOf(t, ch); got.err != nil || !got.out.Taken {
			t.Fatalf("accepted: %+v", got)
		}
		if out, err := svc.WaitTaken(ctx, hexID(good)); err != nil || !out.Taken {
			t.Fatalf("asked again: %+v %v", out, err)
		}
		// Mined: the row is gone; the node's fact answers.
		e.headers(e.mine(good))
		a.Mined(hexID(good), good.MerklePath.Bytes(), e.c.Height(), "")
		e.waitStatus(good, "mined", 0)
		eventually(t, time.Minute, "the row settled", func() bool { return len(svc.Queued()) == 0 })
		if out, err := svc.WaitTaken(ctx, hexID(good)); err != nil || !out.Taken {
			t.Fatalf("mined, asked again: %+v %v", out, err)
		}

		bad := e.token(f, 1)
		a.Answer(hexID(bad), arctest.Invalid)
		ch = waitTaken(ctx, t, svc, bad)
		if r := e.submit("ov1", e.beef(bad)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
		if got := takenOf(t, ch); got.err != nil || got.out.Taken || got.out.Reason != "REJECTED" {
			t.Fatalf("invalid: %+v", got)
		}
		e.waitStatus(bad, "rejected", 0)
		eventually(t, time.Minute, "the rejected row settled", func() bool { return len(svc.Queued()) == 0 })
		if out, err := svc.WaitTaken(ctx, hexID(bad)); err != nil || out.Taken || out.Reason != "REJECTED" {
			t.Fatalf("rejected, asked again: %+v %v", out, err)
		}

		// Never taken (busy at every post): the caller's context ends the wait; nothing kept.
		busy := e.token(f, 2)
		a.Answer(hexID(busy), arctest.Busy)
		cctx, cancel := context.WithCancel(ctx)
		ch = waitTaken(cctx, t, svc, busy)
		if r := e.submit("ov1", e.beef(busy)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
		eventually(t, time.Minute, "posted twice", func() bool { return len(postsOf(a, busy)) >= 2 })
		select {
		case got := <-ch:
			t.Fatalf("a busy broadcaster answered the wait: %+v", got)
		default:
		}
		cancel()
		if got := takenOf(t, ch); !errors.Is(got.err, context.Canceled) {
			t.Fatalf("the caller gone: %+v", got)
		}
		if n := svc.Held(hexID(busy)); n != 0 {
			t.Fatalf("%d holds kept after the caller left", n)
		}
		// A deadline the same way.
		dctx, dcancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer dcancel()
		if _, err := svc.WaitTaken(dctx, hexID(busy)); !errors.Is(err, context.DeadlineExceeded) || svc.Held(hexID(busy)) != 0 {
			t.Fatalf("a deadline: %v, %d held", err, svc.Held(hexID(busy)))
		}

		// Close ends a held wait.
		ch = waitTaken(ctx, t, svc, busy)
		svc.Close()
		if got := takenOf(t, ch); !errors.Is(got.err, broadcast.ErrClosed) {
			t.Fatalf("closed: %+v", got)
		}
	})
}
