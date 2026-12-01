package host

import (
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/images"
	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/signed"
)

var (
	reKey    = regexp.MustCompile(`^0[23][0-9a-f]{64}$`)                      // router.ts KEY
	reDomain = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]{0,251}[a-z0-9])?$`) // router.ts DOMAIN
)

// BootRow boots a row's empty store from an image before its first hydration (router.ts:1219-1228,
// boot.ts bootStore): a machine of its own over the row's set (no wallet), images.Boot, stopped; the
// row's identity and tree recorded. owner (hex, "" none): born owned — root granted to it in the
// genesis. appConfig: the apps' config at birth.
func (h *Host) BootRow(handle string, img images.Image, owner string, appConfig map[string]map[string]any) (images.Booted, error) {
	row, ok := h.Row(handle)
	if !ok {
		return images.Booted{}, fmt.Errorf("no instance %s", handle)
	}
	h.mu.Lock()
	_, loaded := h.loaded.get(handle)
	h.mu.Unlock()
	if loaded {
		return images.Booted{}, fmt.Errorf("%s is loaded: boot only an empty store", handle)
	}
	identity := h.o.Keys.Wallet(handle, h.rand).IdentityKey()
	c := h.ImageConfig(row, identity, owner)
	if appConfig != nil {
		c.AppConfig = appConfig
	}
	m, err := h.open(row, nil)
	if err != nil {
		return images.Booted{}, err
	}
	b, err := images.Boot(m, img, c, h.now())
	if serr := h.stopMachine(handle, m); err == nil {
		err = serr
	}
	if err != nil {
		return images.Booted{}, err
	}
	f := hostdb.Fields{Identity: &identity}
	if b.Tree != nil {
		t := cbor.CID(b.Tree).String()
		f.Tree = &t
	}
	if _, err := h.o.DB.Add(handle, f); err != nil {
		return images.Booted{}, err
	}
	return b, nil
}

// ImageConfig is what this host brings to an image's genesis (router.ts:1237-1244): the instance's
// identity, handle and domain, the host's network and defaults, the fuel override, and the grants it
// adds — chain.status for its status service key when StatusGrant (misfit 2: a host MAY), root for
// owner when the instance is born owned.
func (h *Host) ImageConfig(row hostdb.Row, identity, owner string) images.GenesisConfig {
	grants := map[string][]string{}
	if h.o.StatusGrant {
		grants[statusRole] = []string{h.StatusKey()}
	}
	if owner != "" {
		grants["root"] = []string{owner}
	}
	c := images.GenesisConfig{
		Identity: identity, Handle: row.Handle, Domain: row.Domain, Network: h.o.Network,
		Grants: grants, Defaults: h.o.Defaults,
		Warn: func(l string) { h.say(row.Handle, l) },
	}
	if h.o.FuelPerStep != "" {
		c.Overrides = map[string]string{"fuelPerStep": h.o.FuelPerStep}
	}
	return c
}

// CreateOptions are a create's (router.ts:1294): the image by name ("" default); born Owned; or a Claim
// (the owner's signed claim record), or NeedsClaim (a one-key host's own key claims it); Publish (nil:
// true); the handle's Domain ("" the host's); AppConfig at birth; Topics the overlay names it is routed
// by; Libp2p the host's setting (nil: unset — the default rule).
type CreateOptions struct {
	Image             string
	Owned, NeedsClaim bool
	Publish           *bool
	Domain            string
	Claim             map[string]any
	AppConfig         map[string]map[string]any
	Topics            []string
	Libp2p            *bool
}

// CreateInstance is a new instance from an image, for owner (router.ts:1294-1333): the row, disabled;
// its store booted from the image; its machine started unpublished; claimed (born owned, the owner's
// claim, or a one-key host's own) as asked; then enabled (Publish). A refusal leaves the row disabled
// (its store kept for a look). → handle, identity, url.
func (h *Host) CreateInstance(handle, owner string, o CreateOptions) (string, string, string, error) {
	fail := func(err error) (string, string, string, error) { return "", "", "", err }
	if !hostdb.ValidHandle(handle) {
		return fail(fmt.Errorf(`handle %s: lower-case letters, digits and "-", at most 63, as a hostname label; or a token id <txid>_<vout> (path-only, #161)`, door.Stringify(handle)))
	}
	if h.Reserved(handle) {
		return fail(fmt.Errorf("handle %s is reserved", handle))
	}
	if !reKey.MatchString(owner) {
		return fail(errors.New("owner: not an identity key (33 bytes)"))
	}
	// The image resolved before the row is made (router.ts:1298 checks a named one exists; I.10's Resolver
	// resolves it whole: an image that does not load is refused here too).
	img, err := h.o.Images(o.Image)
	if err != nil {
		return fail(err)
	}
	if o.Domain != "" && !reDomain.MatchString(o.Domain) {
		return fail(fmt.Errorf("domain %s: a host name, lower case", door.Stringify(o.Domain)))
	}
	if o.Owned && (o.Claim != nil || o.NeedsClaim) {
		return fail(errors.New("an owned instance is born owned (#164): no claim"))
	}
	if o.Claim != nil {
		if err := claimProblem(o.Claim, owner); err != nil {
			return fail(err)
		}
	}
	shared := h.o.Keys.Shared()
	if !o.Owned && o.Claim == nil && o.NeedsClaim && !shared {
		return fail(errors.New("claim: the owner's signed claim (a request to /kernel/claim signed by the owner), or a one-key host's own"))
	}
	if _, ok := h.Row(handle); ok {
		return fail(fmt.Errorf("handle %s is taken", handle))
	}
	spec := h.o.Spec + "#" + handle
	if set, err := h.o.Store.Set(handle, true); err == nil {
		if _, ok, _ := set.Pointer(index.Pointer); ok {
			return fail(fmt.Errorf("handle %s: a store is at %s already", handle, spec))
		}
	}
	domain := o.Domain
	if domain == "" {
		domain = h.Domain()
	}
	disabled := "disabled"
	f := hostdb.Fields{Store: &h.o.Spec, Status: &disabled, Domain: &domain}
	if len(o.Topics) > 0 {
		t := string(door.Stringify(o.Topics))
		f.Topics = &t
	}
	if o.Libp2p != nil {
		s := "off"
		if *o.Libp2p {
			s = "on"
		}
		f.Libp2p = &s
	}
	if _, err := h.o.DB.Add(handle, f); err != nil {
		return fail(err)
	}
	h.mu.Lock()
	h.unpublished[handle] = true
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.unpublished, handle)
		h.mu.Unlock()
	}()
	bootOwner := ""
	if o.Owned {
		bootOwner = owner
	}
	if _, err := h.BootRow(handle, img, bootOwner, o.AppConfig); err != nil {
		return fail(err)
	}
	l, err := h.Hydrate(handle)
	if err != nil {
		return fail(err)
	}
	claim := o.Claim
	if claim == nil && !o.Owned && o.NeedsClaim && shared {
		w := h.o.Keys.Wallet("", h.rand)
		if me := w.IdentityKey(); owner != me {
			return fail(fmt.Errorf("owner: on a one-key host the claim is the host's own key's (%s): name it, or give the owner's signed claim", short(me)))
		}
		recipient, _ := hex.DecodeString(l.Identity)
		if claim, err = signed.Claim(w, recipient, "", "", h.rand); err != nil {
			return fail(err)
		}
	}
	if claim != nil {
		if _, _, err := h.messageRecord(handle, claim); err != nil {
			return fail(fmt.Errorf("the claim was refused (%s); %s is left disabled", err.Error(), handle))
		}
		if !h.claimedBy(l, owner) {
			return fail(fmt.Errorf("the claim was taken but root is not %s (its log says why); %s is left disabled", short(owner), handle))
		}
	}
	publish := o.Publish == nil || *o.Publish
	if publish {
		if _, err := h.o.DB.SetStatus(handle, "enabled"); err != nil {
			return fail(err)
		}
	}
	h.mu.Lock()
	_, told := h.sentChain[handle]
	h.mu.Unlock()
	line := fmt.Sprintf("created %s (%s) from the %s image", handle, short(l.Identity), orDefault(o.Image))
	if told {
		if tip, err := h.chain.ChainTip(); err == nil && tip != nil {
			line += fmt.Sprintf(" (its chain to %d)", tip.Height)
		}
	}
	switch {
	case o.Owned:
		line += fmt.Sprintf(", owned by %s (born owned, #164)", short(owner))
	case claim != nil:
		line += ", claimed by " + short(owner)
		if o.Claim == nil {
			line += " (the host's own key, #162)"
		}
	default:
		line += ", unclaimed (its claim row from anyone)"
	}
	if publish {
		line += ", at " + h.OriginOf(handle)
	}
	h.say("router", line)
	return handle, l.Identity, h.OriginOf(handle), nil
}

func orDefault(s string) string {
	if s == "" {
		return "default"
	}
	return s
}

// claimedBy (router.ts:1268-1273): whether owner holds root on the instance (its head `grants`).
func (h *Host) claimedBy(l *Loaded, owner string) bool {
	root, err := l.Machine.Head("grants")
	if err != nil || root == nil {
		return false
	}
	v, ok, err := l.Machine.Get(root)
	if err != nil || !ok {
		return false
	}
	g, _ := v.(map[string]any)
	roles, _ := g["roles"].(map[string]any)
	keys, _ := roles["root"].([]any)
	for _, k := range keys {
		if b, ok := k.([]byte); ok && hex.EncodeToString(b) == owner {
			return true
		}
	}
	return false
}

// claimProblem (router.ts:1999-2005): why a claim cannot be handed in for owner. The signature is the
// kernel's to check.
func claimProblem(c map[string]any, owner string) error {
	p, _ := c["payload"].(map[string]any)
	if c["kind"] != "request" || !truthy(c["payload"]) {
		return errors.New("claim: a request record (src/client/raw.ts signClaim)")
	}
	if p == nil || p["path"] != signed.ClaimPath {
		return fmt.Errorf("claim: a request to %s", signed.ClaimPath)
	}
	sig, _ := c["signature"].(map[string]any)
	sender, isBytes := sig["sender"].([]byte)
	if sig["scheme"] != "signed" || !isBytes {
		return errors.New("claim: signed (the `signed` scheme)")
	}
	if hex.EncodeToString(sender) != owner {
		return errors.New("claim: its sender is not the owner")
	}
	return nil
}

// StartInstance is the host's own action (router.ts:1348-1357): the row enabled (published under its
// hostname) and hydrated; topics (nil: kept) replace the overlay names it is routed by. → its url.
func (h *Host) StartInstance(handle string, topics []string) (string, error) {
	if _, ok := h.Row(handle); !ok {
		return "", fmt.Errorf("no instance %s", handle)
	}
	if topics != nil {
		seen := map[string]bool{}
		for _, t := range topics {
			if t == "" || seen[t] {
				return "", errors.New("topics: the overlay names the host routes to it, [text, …], each non-empty, no duplicates")
			}
			seen[t] = true
		}
		if _, err := h.o.DB.SetTopics(handle, topics); err != nil {
			return "", err
		}
	}
	if _, err := h.o.DB.SetStatus(handle, "enabled"); err != nil {
		return "", err
	}
	if _, err := h.Hydrate(handle); err != nil {
		return "", err
	}
	h.say("router", handle+": started")
	return h.OriginOf(handle), nil
}

// StopInstance is the host's own action (router.ts:1364-1373): the row disabled (unpublished), its
// machine stopped, off its libp2p node (its beacons stop beating), its event streams closed.
func (h *Host) StopInstance(handle string) error {
	if _, ok := h.Row(handle); !ok {
		return fmt.Errorf("no instance %s", handle)
	}
	if _, err := h.o.DB.SetStatus(handle, "disabled"); err != nil {
		return err
	}
	h.mu.Lock()
	l, ok := h.loaded.get(handle)
	if ok {
		h.loaded.del(handle)
	}
	h.mu.Unlock()
	if ok {
		_ = h.stopMachine(handle, l.Machine)
	}
	if h.o.P2P != nil {
		_ = h.o.P2P.Declare(handle, nil) // off its libp2p node: its beacons stop beating
	}
	if h.o.Followers != nil {
		h.o.Followers.Drop(handle)
	}
	h.say("router", handle+": stopped")
	return nil
}
