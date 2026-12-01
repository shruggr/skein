// GH8's p2p vectors (plan-go-host-g3-g5.md D "GH8"): the Node host's own hostP2PConfig over settings (the
// environment and $SKEIN_HOME/host.env), bootstrapDials, anyPort, isPrivateAddr, skeinDhtProtocol and peerHost,
// written to host-go/testdata/p2p/vectors.json for host-go/p2p's tests. Only CALLS the Node host.
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/p2p-vectors.ts

import { mkdirSync, mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { multiaddr } from "@multiformats/multiaddr";
import { PrivateKey } from "@bsv/sdk";
import { anyPort, bootstrapDials, hostP2PConfig, isPrivateAddr, peerHost, peerIdOf, skeinDhtProtocol } from "../../src/host/p2p.ts";

const OUT = join(dirname(new URL(import.meta.url).pathname), "../testdata/p2p/vectors.json");
const dir = mkdtempSync(join(tmpdir(), "p2p-vectors-"));
// The certificate's paths are written as @DIR@/… (the Go test makes the same two files in its own directory).
const cert = "@DIR@/cert.pem", key = "@DIR@/key.pem";
writeFileSync(join(dir, "cert.pem"), "CERT PEM\n");
writeFileSync(join(dir, "key.pem"), "KEY PEM\n");
const real = (vars: Record<string, string>) => Object.fromEntries(Object.entries(vars).map(([k, v]) => [k, v.replace("@DIR@", dir)]));

// settings: {vars, file (host.env text or null)}
const cases: Array<{ vars: Record<string, string>; file: string | null }> = [
  { vars: {}, file: null },
  { vars: { SKEIN_LIBP2P_DHT: "OFF", SKEIN_LIBP2P_UPNP: "off", SKEIN_LIBP2P_MDNS: "On" }, file: null },
  { vars: { SKEIN_LIBP2P_DHT: "client", SKEIN_LIBP2P_UPNP: "1", SKEIN_LIBP2P_MDNS: "yes" }, file: null },
  { vars: { SKEIN_LIBP2P_DHT: "server", SKEIN_LIBP2P_UPNP: "NO", SKEIN_LIBP2P_MDNS: "0" }, file: null },
  { vars: { SKEIN_LIBP2P_DHT: "bogus" }, file: null },
  { vars: { SKEIN_LIBP2P_UPNP: "maybe" }, file: null },
  { vars: { SKEIN_LIBP2P_UPNP: "TRUE" }, file: null },
  { vars: { SKEIN_LIBP2P_DHT: "" , SKEIN_LIBP2P_UPNP: "" }, file: null },
  { vars: { SKEIN_LIBP2P_LISTEN: "/ip4/127.0.0.1/tcp/1, /ip4/127.0.0.1/tcp/2/ws\n/ip6/::1/tcp/3" }, file: null },
  { vars: { SKEIN_LIBP2P_LISTEN: " , " }, file: null },
  { vars: { SKEIN_NETWORK: "test" }, file: null },
  { vars: { SKEIN_NETWORK: "test", SKEIN_LIBP2P_BOOTSTRAP: "off" }, file: null },
  { vars: { SKEIN_NETWORK: "test", SKEIN_LIBP2P_BOOTSTRAP: " OFF " }, file: null },
  { vars: { SKEIN_NETWORK: "test", SKEIN_LIBP2P_BOOTSTRAP: "/ip4/1.2.3.4/tcp/1/p2p/16Uiu2HAmVN7Cc7TrFGVrbdoV1mMGBF8LQBvPZ5trzgPArfagBRSB,/ip4/5.6.7.8/tcp/2" }, file: null },
  { vars: { SKEIN_NETWORK: "regtest", SKEIN_LIBP2P_BOOTSTRAP: "a b  c" }, file: null },
  { vars: { SKEIN_LIBP2P_RELAYS: "/ip4/1.1.1.1/tcp/1/p2p/16Uiu2HAmVN7Cc7TrFGVrbdoV1mMGBF8LQBvPZ5trzgPArfagBRSB/" }, file: null },
  { vars: { SKEIN_LIBP2P_TLS_CERT: cert, SKEIN_LIBP2P_TLS_KEY: key }, file: null },
  { vars: { SKEIN_LIBP2P_TLS_CERT: cert }, file: null },
  { vars: { SKEIN_LIBP2P_TLS_CERT: "@DIR@/none.pem", SKEIN_LIBP2P_TLS_KEY: key }, file: null },
  { vars: {}, file: "SKEIN_LIBP2P_DHT=server\nexport SKEIN_LIBP2P_UPNP='off'\n  SKEIN_LIBP2P_MDNS=\"on\"\nSKEIN_NETWORK=test\nSKEIN_LIBP2P_BOOTSTRAP=\"off'\nOTHER=1\n# SKEIN_LIBP2P_DHT=client\nSKEIN_LIBP2P_LISTEN=  /ip4/127.0.0.1/tcp/9  \n" },
  { vars: { SKEIN_LIBP2P_DHT: "client" }, file: "SKEIN_LIBP2P_DHT=server\nSKEIN_LIBP2P_UPNP=off\n" },
  { vars: { SKEIN_LIBP2P_DHT: "" }, file: "SKEIN_LIBP2P_DHT=server\n" },
  { vars: {}, file: "SKEIN_LIBP2P_DHT=nope\n" },
  { vars: {}, file: "skein_libp2p_dht=off\nSKEIN_LIBP2P_dht=off\nSKEIN_LIBP2P_RELAYS=\"\"\n" },
];
const config = cases.map((c, i) => {
  let home: string | undefined;
  if (c.file !== null) { home = join(dir, `home${i}`); mkdirSync(home); writeFileSync(join(home, "host.env"), c.file); }
  try {
    const r = hostP2PConfig(real(c.vars), home);
    return { ...c, config: { listen: r.listen, bootstrap: r.bootstrap, dht: r.dht, relays: r.relays, mdns: r.mdns, upnp: !!r.upnp, tlsCert: r.tls?.cert ?? "", tlsKey: r.tls?.key ?? "" } };
  } catch (e) { return { ...c, error: (e as Error).message.replaceAll(dir, "@DIR@") }; }
});

const self = "16Uiu2HAmVN7Cc7TrFGVrbdoV1mMGBF8LQBvPZ5trzgPArfagBRSB";
const other = peerIdOf(PrivateKey.fromHex("33".repeat(32))).toString();
const boot = [`/ip4/1.2.3.4/tcp/1/p2p/${self}`, `/ip4/1.2.3.4/tcp/2/p2p/${other}`, "/ip4/9.9.9.9/tcp/3", "not an address", `/dns4/x.example/tcp/4/p2p/${other}`, "/ip4/1.2.3.4/tcp/5"];
const dials = [new Set<string>(), new Set([other])].map((connected) => {
  const bad: string[] = [];
  return { connected: [...connected], dials: bootstrapDials(boot, self, connected, (a) => bad.push(a)), bad };
});

const addrs = ["/ip4/127.0.0.1/tcp/1", "/ip4/10.0.0.1/tcp/1", "/ip4/192.168.1.1/tcp/1", "/ip4/8.8.8.8/tcp/1", "/ip6/::1/tcp/1", "/ip6/2001:4860::1/tcp/1",
  "/dns4/localhost/tcp/1", "/dns4/a.localhost/tcp/1", "/dns4/example.com/tcp/1", "/ip4/0.0.0.0/tcp/1", "/ip4/100.64.0.1/tcp/1", "/ip4/169.254.1.1/tcp/1", "/ip6/fe80::1/tcp/1", "/ip6/fc00::1/tcp/1", "/p2p-circuit"];
const priv = addrs.map((a) => ({ addr: a, private: isPrivateAddr(multiaddr(a)) }));

const ports = [["/ip4/0.0.0.0/tcp/7534", "/ip6/::/tcp/7534", "/ip4/127.0.0.1/tcp/0/ws", "/ip4/0.0.0.0/tcp/75340", "/ip4/0.0.0.0/tcp/7534/ws"]].map((l) => ({ listen: l, any: anyPort(l) }));
const nets = ["main", "test", "regtest", "", "other"].map((n) => ({ network: n, protocol: n === "" ? skeinDhtProtocol() : skeinDhtProtocol(n) }));
const hosts = [self, other, `/ip4/1.2.3.4/tcp/1/p2p/${other}`].map((p) => ({ peer: p, host: peerHost(p) }));

mkdirSync(dirname(OUT), { recursive: true });
writeFileSync(OUT, JSON.stringify({ config, dials, private: priv, ports, networks: nets, hosts }, null, 1) + "\n");
console.log(`${OUT}: ${config.length} settings, ${dials.length} dial sets, ${priv.length} addresses, ${nets.length} networks, ${hosts.length} hosts`);
