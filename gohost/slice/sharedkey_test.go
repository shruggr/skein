//go:build step5

// Not built: step 5 (design-agreed-2026-12-05): this app is not ported to the host's chain service yet (apptest.NotPorted).
// These tests drove the app over the chain node, which is gone (plan-chain-slice-go.md G5); they come
// back, ported or removed, with the app.

package slice

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/keys"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
	"github.com/shruggr/skein/gohost/testsupport/arctest"
)

// The shared-key host mode (BUILD-host H1; plan-ox-host.md §3): one key file, read and never made,
// every instance's key; the service keys its children as a master's; one libp2p node for the host.

// sharedKey: a throwaway key in a key file outside the home (mode 0600) and the key.
func sharedKey(t testing.TB) (string, *ec.PrivateKey) {
	t.Helper()
	k, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "one.key")
	if err := os.WriteFile(path, []byte(k.Hex()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, k
}

// kernelWire: the kernel's side of the `wallet` request for one instance (pool.Config.Wallet is the
// host's Keys.Answer): go-sdk's transceiver writes the frames.
type kernelWire struct {
	k      *keys.Keys
	handle string
}

func (w kernelWire) TransmitToWallet(ctx context.Context, frame []byte) ([]byte, error) {
	return w.k.Answer(ctx, w.handle, frame), nil
}

// H1: on a shared-key home two instances (and the node) have the one key as their identity and the
// kernel's wallet answers the same signature for both; no master key is made; the status key is the
// one key's child `status` and the node this host made grants it `chain.status`, so a rejection it
// attests is taken; two instances serving two topics run ONE libp2p node (one peer ID, the one
// key's child `libp2p`) and announce their states signed by the one key.
func TestSharedKeyHost(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		file, one := sharedKey(t)
		e := prepare(t, b, opts{})
		e.cfg.KeyFile = file
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{})
		p := e.peers()
		e.start()
		e.startBroadcast(svc)
		e.startPeers(p)
		if !e.h.Keys().Shared() {
			t.Fatal("the host's keys are not the shared-key mode")
		}
		if _, err := os.Stat(filepath.Join(e.cfg.Home, keys.MasterKeyName)); err == nil {
			t.Fatal("a master key was made in a shared-key home")
		}
		ctx := context.Background()
		// Two instances, each a topic of its own.
		for _, x := range []struct {
			h   string
			reg apptest.Registration
		}{{"ov1", apptest.DemoRegistrations[0]}, {"ov2", apptest.DemoRegistrations[1]}} {
			if _, err := e.h.Maker().Create(ctx, x.h, e.ovImage); err != nil {
				t.Fatal(err)
			}
			if err := apptest.SetUp(ctx, e.root, e.identity(x.h), serveTo(e.h, x.h), []apptest.Registration{x.reg}); err != nil {
				t.Fatal(err)
			}
		}
		for _, h := range []string{"ov1", "ov2", node} {
			if !bytes.Equal(e.identity(h), one.PubKey().Compressed()) {
				t.Fatalf("%s: the identity is not the shared key", h)
			}
		}
		args := wallet.CreateSignatureArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: wallet.Protocol{SecurityLevel: 2, Protocol: "shared key test"},
			KeyID: "1", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeSelf}}, Data: []byte("the same message")}
		var sigs [][]byte
		for _, h := range []string{"ov1", "ov2"} {
			r, err := (&substrates.WalletWireTransceiver{Wire: kernelWire{e.h.Keys(), h}}).CreateSignature(ctx, args, "")
			if err != nil {
				t.Fatal(err)
			}
			sigs = append(sigs, r.Signature.Serialize())
		}
		if !bytes.Equal(sigs[0], sigs[1]) {
			t.Fatal("the kernel's wallet signs differently for two instances of one key")
		}

		// The status key and the node's grant: an attested rejection is taken.
		want, err := keys.ProviderKey(one, "status")
		if err != nil {
			t.Fatal(err)
		}
		statusKey := e.h.StatusKey().PubKey().Compressed()
		if !bytes.Equal(statusKey, want.PubKey().Compressed()) {
			t.Fatal("the status key is not the shared key's child `status`")
		}
		f := e.fund(1)
		bad := e.token(f, 0)
		a.Answer(hexID(bad), arctest.Invalid)
		if r := e.submit("ov1", e.beef(bad)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
		e.waitStatus(bad, "rejected", 0)
		if by := e.rejectedBy(bad); len(by) != 1 || !bytes.Equal(by[0], statusKey) {
			t.Fatalf("the rejection's senders: %x (the status key %x)", by, statusKey)
		}

		// One node for both instances: its peer ID the shared key's child `libp2p`.
		eventually(t, time.Minute, "both on the network", func() bool {
			return slices.Contains(p.Joined("ov1"), "tm_demo") && slices.Contains(p.Joined("ov2"), "tm_chain_demo")
		})
		id1, _ := p.PeerID("ov1")
		id2, _ := p.PeerID("ov2")
		pk, _ := wallet.NewKeyDeriver(one).DerivePrivateKey(wallet.Protocol{SecurityLevel: 2, Protocol: "skein instance"}, "libp2p", wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
		lk, err := crypto.UnmarshalSecp256k1PrivateKey(pk.Serialize())
		if err != nil {
			t.Fatal(err)
		}
		wantID, _ := peer.IDFromPrivateKey(lk)
		if id1 != id2 || id1 != wantID {
			t.Fatalf("peer IDs %s, %s; want one, %s", id1, id2, wantID)
		}
		joined := p.Joined("ov1")
		for _, ch := range []string{"tm_demo", "tm_demo-live", "tm_chain_demo", "tm_chain_demo-live"} {
			if !slices.Contains(joined, ch) {
				t.Fatalf("the one node is not on %s: %v", ch, joined)
			}
		}
		eventually(t, time.Minute, "both states announced by the shared key", func() bool {
			for _, topic := range []string{"tm_demo", "tm_chain_demo"} {
				ls := p.LiveOn("ov1", topic)
				if len(ls) != 1 || !bytes.Equal(ls[0].Sender, one.PubKey().Compressed()) {
					return false
				}
			}
			return true
		})
	})
}
