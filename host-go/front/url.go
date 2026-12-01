package front

// The request's URL as the Node host makes it: `new URL("http://" + Host + req.url)` (router.ts:1922, :1935),
// the WHATWG URL Standard's basic URL parser (Node: Ada) — dot segments, the path/query/fragment
// percent-encode sets, backslashes, hosts (IPv4 numbers, IPv6, UTS #46 for a non-ASCII domain), ports.
// The request record's path and query are this parser's pathname and search (door.ts:43): byte for byte.
// net/url is not used: it decides differently.

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"

	"github.com/shruggr/skein/host-go/wallet"
)

// URL is a parsed URL's parts as Node's URL gives them.
type URL struct {
	Href, Host, Hostname, Pathname, Search string
	// Query: the searchParams (URLSearchParams over the query): Get gives the first value, as get() does.
	Query url.Values
}

// ErrInvalidURL is the parser's failure; its text is Node's ("Invalid URL").
var ErrInvalidURL = errors.New("Invalid URL")

// ParseURL is `new URL("http://" + host + target)`.
func ParseURL(host, target string) (*URL, error) {
	return parseAbsolute("http://" + host + target)
}

// parseAbsolute is `new URL(input)` with no base.
func parseAbsolute(input string) (*URL, error) {
	r, ok := basicParse(input)
	if !ok {
		return nil, ErrInvalidURL
	}
	u := &URL{Hostname: r.hostString(), Pathname: r.pathname(), Search: r.search()}
	u.Host = u.Hostname
	if r.port >= 0 {
		u.Host += ":" + strconv.Itoa(r.port)
	}
	u.Href = r.href()
	u.Query = url.Values{}
	if r.query != nil {
		for _, kv := range formURLDecode(*r.query) {
			u.Query[kv[0]] = append(u.Query[kv[0]], kv[1])
		}
	}
	return u, nil
}

type rec struct {
	scheme             string
	username, password string
	host               *string
	port               int // -1: none
	path               []string
	opaque             *string
	query, fragment    *string
}

func (r *rec) hostString() string {
	if r.host == nil {
		return ""
	}
	return *r.host
}

func (r *rec) pathname() string {
	if r.opaque != nil {
		return *r.opaque
	}
	var b strings.Builder
	for _, s := range r.path {
		b.WriteByte('/')
		b.WriteString(s)
	}
	return b.String()
}

func (r *rec) search() string {
	if r.query == nil || *r.query == "" {
		return ""
	}
	return "?" + *r.query
}

func (r *rec) href() string {
	var b strings.Builder
	b.WriteString(r.scheme)
	b.WriteByte(':')
	if r.host != nil {
		b.WriteString("//")
		if r.username != "" || r.password != "" {
			b.WriteString(r.username)
			if r.password != "" {
				b.WriteByte(':')
				b.WriteString(r.password)
			}
			b.WriteByte('@')
		}
		b.WriteString(*r.host)
		if r.port >= 0 {
			b.WriteByte(':')
			b.WriteString(strconv.Itoa(r.port))
		}
	} else if r.opaque == nil && len(r.path) > 1 && r.path[0] == "" {
		b.WriteString("/.")
	}
	b.WriteString(r.pathname())
	if r.query != nil {
		b.WriteByte('?')
		b.WriteString(*r.query)
	}
	if r.fragment != nil {
		b.WriteByte('#')
		b.WriteString(*r.fragment)
	}
	return b.String()
}

var specialPorts = map[string]int{"ftp": 21, "file": -1, "http": 80, "https": 443, "ws": 80, "wss": 443}

const eof = -1

func asciiAlpha(c rune) bool    { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func asciiDigit(c rune) bool    { return c >= '0' && c <= '9' }
func asciiHexDigit(c rune) bool { return asciiDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }

// The percent-encode sets.
func c0Control(c rune) bool { return c < 0x20 || c > 0x7E }
func fragmentSet(c rune) bool {
	return c0Control(c) || c == ' ' || c == '"' || c == '<' || c == '>' || c == '`'
}
func querySet(c rune) bool {
	return c0Control(c) || c == ' ' || c == '"' || c == '#' || c == '<' || c == '>'
}
func specialQuerySet(c rune) bool { return querySet(c) || c == '\'' }
func pathSet(c rune) bool {
	return querySet(c) || c == '?' || c == '^' || c == '`' || c == '{' || c == '}'
}
func userinfoSet(c rune) bool {
	return pathSet(c) || c == '/' || c == ':' || c == ';' || c == '=' || c == '@' || c == '[' || c == '\\' || c == ']' || c == '|'
}

func percentEncode(b *strings.Builder, c rune, set func(rune) bool) {
	if !set(c) {
		b.WriteRune(c)
		return
	}
	var buf [4]byte
	n := utf8.EncodeRune(buf[:], c)
	for _, x := range buf[:n] {
		b.WriteByte('%')
		b.WriteByte("0123456789ABCDEF"[x>>4])
		b.WriteByte("0123456789ABCDEF"[x&15])
	}
}

func isSingleDot(s string) bool { return s == "." || strings.EqualFold(s, "%2e") }
func isDoubleDot(s string) bool {
	switch strings.ToLower(s) {
	case "..", ".%2e", "%2e.", "%2e%2e":
		return true
	}
	return false
}

func isWindowsDriveLetter(s []rune, normalized bool) bool {
	return len(s) == 2 && asciiAlpha(s[0]) && (s[1] == ':' || !normalized && s[1] == '|')
}

func startsWithWindowsDriveLetter(in []rune, p int) bool {
	if len(in)-p < 2 || !asciiAlpha(in[p]) || (in[p+1] != ':' && in[p+1] != '|') {
		return false
	}
	if len(in)-p == 2 {
		return true
	}
	switch in[p+2] {
	case '/', '\\', '?', '#':
		return true
	}
	return false
}

func (r *rec) shortenPath() {
	if r.scheme == "file" && len(r.path) == 1 && isWindowsDriveLetter([]rune(r.path[0]), true) {
		return
	}
	if len(r.path) > 0 {
		r.path = r.path[:len(r.path)-1]
	}
}

// basicParse is the basic URL parser with no base and no state override.
func basicParse(s string) (*rec, bool) {
	s = strings.TrimFunc(s, func(c rune) bool { return c <= 0x20 })
	in := make([]rune, 0, len(s))
	for _, c := range s {
		if c == '\t' || c == '\n' || c == '\r' {
			continue
		}
		in = append(in, c)
	}
	at := func(i int) rune {
		if i < 0 || i >= len(in) {
			return eof
		}
		return in[i]
	}
	r := &rec{port: -1}
	special := false
	var buf strings.Builder
	atSign, insideBrackets, passwordToken := false, false, false

	const (
		schemeStart = iota
		scheme
		specialRelativeOrAuthority
		specialAuthoritySlashes
		specialAuthorityIgnoreSlashes
		pathOrAuthority
		authority
		hostState
		portState
		fileState
		fileSlash
		fileHost
		pathStart
		pathState
		opaquePath
		queryState
		fragmentState
	)
	_ = specialRelativeOrAuthority
	state := schemeStart
	for p := 0; ; p++ {
		c := at(p)
		switch state {
		case schemeStart:
			if asciiAlpha(c) {
				buf.WriteRune(c | 0x20)
				state = scheme
			} else {
				return nil, false // no scheme, no base
			}
		case scheme:
			if asciiAlpha(c) || asciiDigit(c) || c == '+' || c == '-' || c == '.' {
				if asciiAlpha(c) {
					c |= 0x20
				}
				buf.WriteRune(c)
			} else if c == ':' {
				r.scheme = buf.String()
				buf.Reset()
				_, special = specialPorts[r.scheme]
				switch {
				case r.scheme == "file":
					state = fileState
				case special:
					state = specialAuthoritySlashes
				case at(p+1) == '/':
					state = pathOrAuthority
					p++
				default:
					e := ""
					r.opaque = &e
					state = opaquePath
				}
			} else {
				return nil, false
			}
		case specialAuthoritySlashes:
			if c == '/' && at(p+1) == '/' {
				state = specialAuthorityIgnoreSlashes
				p++
			} else {
				state = specialAuthorityIgnoreSlashes
				p--
			}
		case specialAuthorityIgnoreSlashes:
			if c != '/' && c != '\\' {
				state = authority
				p--
			}
		case pathOrAuthority:
			if c == '/' {
				state = authority
			} else {
				state = pathState
				p--
			}
		case authority:
			if c == '@' {
				b := []rune(buf.String())
				if atSign {
					b = append([]rune("%40"), b...)
				}
				atSign = true
				var un, pw strings.Builder
				un.WriteString(r.username)
				pw.WriteString(r.password)
				for _, cp := range b {
					if cp == ':' && !passwordToken {
						passwordToken = true
						continue
					}
					if passwordToken {
						percentEncode(&pw, cp, userinfoSet)
					} else {
						percentEncode(&un, cp, userinfoSet)
					}
				}
				r.username, r.password = un.String(), pw.String()
				buf.Reset()
			} else if c == eof || c == '/' || c == '?' || c == '#' || special && c == '\\' {
				if atSign && buf.Len() == 0 {
					return nil, false
				}
				p -= utf8.RuneCountInString(buf.String()) + 1
				buf.Reset()
				state = hostState
			} else {
				buf.WriteRune(c)
			}
		case hostState:
			if c == ':' && !insideBrackets {
				if buf.Len() == 0 {
					return nil, false
				}
				h, ok := parseHost(buf.String(), !special)
				if !ok {
					return nil, false
				}
				r.host = &h
				buf.Reset()
				state = portState
			} else if c == eof || c == '/' || c == '?' || c == '#' || special && c == '\\' {
				p--
				if special && buf.Len() == 0 {
					return nil, false
				}
				h, ok := parseHost(buf.String(), !special)
				if !ok {
					return nil, false
				}
				r.host = &h
				buf.Reset()
				state = pathStart
			} else {
				if c == '[' {
					insideBrackets = true
				}
				if c == ']' {
					insideBrackets = false
				}
				buf.WriteRune(c)
			}
		case portState:
			if asciiDigit(c) {
				buf.WriteRune(c)
			} else if c == eof || c == '/' || c == '?' || c == '#' || special && c == '\\' {
				if buf.Len() > 0 {
					n := 0
					for _, d := range buf.String() {
						n = n*10 + int(d-'0')
						if n > 65535 {
							return nil, false
						}
					}
					if def, ok := specialPorts[r.scheme]; ok && def == n {
						r.port = -1
					} else {
						r.port = n
					}
					buf.Reset()
				}
				state = pathStart
				p--
			} else {
				return nil, false
			}
		case fileState:
			e := ""
			r.host = &e
			if c == '/' || c == '\\' {
				state = fileSlash
			} else {
				state = pathState
				p--
			}
		case fileSlash:
			if c == '/' || c == '\\' {
				state = fileHost
			} else {
				state = pathState
				p--
			}
		case fileHost:
			if c == eof || c == '/' || c == '\\' || c == '?' || c == '#' {
				p--
				b := buf.String()
				if isWindowsDriveLetter([]rune(b), false) {
					state = pathState
				} else if b == "" {
					e := ""
					r.host = &e
					state = pathStart
				} else {
					h, ok := parseHost(b, false)
					if !ok {
						return nil, false
					}
					if h == "localhost" {
						h = ""
					}
					r.host = &h
					buf.Reset()
					state = pathStart
				}
			} else {
				buf.WriteRune(c)
			}
		case pathStart:
			switch {
			case special:
				state = pathState
				if c != '/' && c != '\\' {
					p--
				}
			case c == '?':
				e := ""
				r.query = &e
				state = queryState
			case c == '#':
				e := ""
				r.fragment = &e
				state = fragmentState
			case c != eof:
				state = pathState
				if c != '/' {
					p--
				}
			}
		case pathState:
			if c == eof || c == '/' || special && c == '\\' || c == '?' || c == '#' {
				seg := buf.String()
				slash := c == '/' || special && c == '\\'
				switch {
				case isDoubleDot(seg):
					r.shortenPath()
					if !slash {
						r.path = append(r.path, "")
					}
				case isSingleDot(seg) && !slash:
					r.path = append(r.path, "")
				case !isSingleDot(seg):
					if r.scheme == "file" && len(r.path) == 0 && isWindowsDriveLetter([]rune(seg), false) {
						rs := []rune(seg)
						seg = string(rs[0]) + ":"
					}
					r.path = append(r.path, seg)
				}
				buf.Reset()
				if c == '?' {
					e := ""
					r.query = &e
					state = queryState
				}
				if c == '#' {
					e := ""
					r.fragment = &e
					state = fragmentState
				}
			} else {
				percentEncode(&buf, c, pathSet)
			}
		case opaquePath:
			if c == '?' {
				e := ""
				r.query = &e
				state = queryState
			} else if c == '#' {
				e := ""
				r.fragment = &e
				state = fragmentState
			} else if c != eof {
				var b strings.Builder
				b.WriteString(*r.opaque)
				percentEncode(&b, c, c0Control)
				o := b.String()
				r.opaque = &o
			}
		case queryState:
			if c == '#' || c == eof {
				set := querySet
				if special {
					set = specialQuerySet
				}
				var b strings.Builder
				b.WriteString(*r.query)
				for _, x := range buf.String() {
					percentEncode(&b, x, set)
				}
				q := b.String()
				r.query = &q
				buf.Reset()
				if c == '#' {
					e := ""
					r.fragment = &e
					state = fragmentState
				}
			} else {
				buf.WriteRune(c)
			}
		case fragmentState:
			if c != eof {
				var b strings.Builder
				b.WriteString(*r.fragment)
				percentEncode(&b, c, fragmentSet)
				f := b.String()
				r.fragment = &f
			}
		}
		if p >= len(in) {
			break
		}
	}
	// The path of a URL with a host and a special scheme is never empty (path start state's "/").
	return r, true
}

// ------------------------------------------------------------------- hosts

func forbiddenHost(c rune) bool {
	switch c {
	case 0, '\t', '\n', '\r', ' ', '#', '/', ':', '<', '>', '?', '@', '[', '\\', ']', '^', '|':
		return true
	}
	return false
}

func forbiddenDomain(c rune) bool { return forbiddenHost(c) || c <= 0x1F || c == '%' || c == 0x7F }

var uts46 = idna.New(idna.MapForLookup(), idna.Transitional(false), idna.CheckHyphens(false),
	idna.CheckJoiners(true), idna.BidiRule(), idna.StrictDomainName(false), idna.VerifyDNSLength(false))

// parseHost is the host parser: the serialized host, or false for failure.
func parseHost(input string, opaque bool) (string, bool) {
	if strings.HasPrefix(input, "[") {
		if !strings.HasSuffix(input, "]") || len(input) < 2 {
			return "", false
		}
		v, ok := ipv6Parse([]rune(input[1 : len(input)-1]))
		if !ok {
			return "", false
		}
		return "[" + ipv6Serialize(v) + "]", true
	}
	if opaque {
		var b strings.Builder
		for _, c := range input {
			if forbiddenHost(c) {
				return "", false
			}
			percentEncode(&b, c, c0Control)
		}
		return b.String(), true
	}
	domain := percentDecodeLossy(input)
	ascii, ok := domainToASCII(domain)
	if !ok || ascii == "" {
		return "", false
	}
	for _, c := range ascii {
		if forbiddenDomain(c) {
			return "", false
		}
	}
	if endsInNumber(ascii) {
		v, ok := ipv4(ascii)
		if !ok {
			return "", false
		}
		return strconv.Itoa(int(v>>24)) + "." + strconv.Itoa(int(v>>16&255)) + "." + strconv.Itoa(int(v>>8&255)) + "." + strconv.Itoa(int(v&255)), true
	}
	return ascii, true
}

// percentDecode: the bytes of s with every %XX decoded.
func percentDecode(s string) []byte {
	b := []byte(s)
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] == '%' && i+2 < len(b) && asciiHexDigit(rune(b[i+1])) && asciiHexDigit(rune(b[i+2])) {
			v, _ := strconv.ParseUint(string(b[i+1:i+3]), 16, 8)
			out = append(out, byte(v))
			i += 2
			continue
		}
		out = append(out, b[i])
	}
	return out
}

// utf8DecodeWithoutBOM: WHATWG "UTF-8 decode without BOM" (lossy; a leading BOM kept).
func utf8DecodeWithoutBOM(b []byte) string {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return "\uFEFF" + wallet.DecodeLossy(b[3:])
	}
	return wallet.DecodeLossy(b)
}

func percentDecodeLossy(s string) string { return utf8DecodeWithoutBOM(percentDecode(s)) }

func domainToASCII(d string) (string, bool) {
	fast := true
	for _, r := range d {
		if r >= 0x80 {
			fast = false
			break
		}
	}
	if fast {
		// an ASCII domain is lowercased, its xn-- labels not decoded: what Node's URL (Ada) does
		return strings.ToLower(d), true
	}
	a, err := uts46.ToASCII(d)
	if err != nil {
		return "", false
	}
	// UTS #46 since 15.1: an xn-- label with nothing after the prefix is an error; x/net/idna lets it
	// through. The labels as mapped are checked for it.
	for _, label := range strings.FieldsFunc(d, func(r rune) bool { return r == '.' || r == 0x3002 || r == 0xFF0E || r == 0xFF61 }) {
		label = strings.Map(func(r rune) rune {
			if uts46Ignored(r) {
				return -1
			}
			return r
		}, label)
		if norm.NFKC.String(strings.ToLower(norm.NFKC.String(label))) == "xn--" {
			return "", false
		}
	}
	return a, true
}

// uts46Ignored: the code points UTS #46 maps to nothing.
func uts46Ignored(r rune) bool {
	switch {
	case r == 0xAD, r == 0x34F, r >= 0x180B && r <= 0x180F, r == 0x200B, r == 0x2060, r == 0x2064,
		r >= 0xFE00 && r <= 0xFE0F, r == 0xFEFF, r >= 0x1BCA0 && r <= 0x1BCA3, r >= 0xE0100 && r <= 0xE01EF:
		return true
	}
	return false
}

func endsInNumber(s string) bool {
	parts := strings.Split(s, ".")
	if parts[len(parts)-1] == "" {
		if len(parts) == 1 {
			return false
		}
		parts = parts[:len(parts)-1]
	}
	last := parts[len(parts)-1]
	if last != "" {
		all := true
		for _, r := range last {
			if !asciiDigit(r) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	_, ok := ipv4Number(last)
	return ok
}

func ipv4Number(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	radix := 10
	if len(s) >= 2 && (s[:2] == "0x" || s[:2] == "0X") {
		radix, s = 16, s[2:]
	} else if len(s) >= 2 && s[0] == '0' {
		radix, s = 8, s[1:]
	}
	if s == "" {
		return 0, true
	}
	var v uint64
	for _, r := range s {
		var d int
		switch {
		case asciiDigit(r):
			d = int(r - '0')
		case r >= 'a' && r <= 'f':
			d = int(r-'a') + 10
		case r >= 'A' && r <= 'F':
			d = int(r-'A') + 10
		default:
			return 0, false
		}
		if d >= radix {
			return 0, false
		}
		if v < 1<<40 {
			v = v*uint64(radix) + uint64(d)
		}
	}
	return v, true
}

func ipv4(s string) (uint64, bool) {
	parts := strings.Split(s, ".")
	if parts[len(parts)-1] == "" && len(parts) > 1 {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > 4 {
		return 0, false
	}
	var nums []uint64
	for _, part := range parts {
		n, ok := ipv4Number(part)
		if !ok {
			return 0, false
		}
		nums = append(nums, n)
	}
	for _, n := range nums[:len(nums)-1] {
		if n > 255 {
			return 0, false
		}
	}
	last := nums[len(nums)-1]
	if last >= 1<<(8*(5-len(nums))) {
		return 0, false
	}
	v := last
	for i, n := range nums[:len(nums)-1] {
		v += n << (8 * (3 - i))
	}
	return v, true
}

// ipv6Parse is the IPv6 parser: the eight pieces, or false.
func ipv6Parse(in []rune) ([8]uint16, bool) {
	var a [8]uint16
	at := func(i int) rune {
		if i >= len(in) {
			return eof
		}
		return in[i]
	}
	pieceIndex, compress := 0, -1
	p := 0
	if at(p) == ':' {
		if at(p+1) != ':' {
			return a, false
		}
		p += 2
		pieceIndex++
		compress = pieceIndex
	}
	for at(p) != eof {
		if pieceIndex == 8 {
			return a, false
		}
		if at(p) == ':' {
			if compress != -1 {
				return a, false
			}
			p++
			pieceIndex++
			compress = pieceIndex
			continue
		}
		value, length := 0, 0
		for length < 4 && asciiHexDigit(at(p)) {
			d, _ := strconv.ParseUint(string(at(p)), 16, 8)
			value = value*16 + int(d)
			p++
			length++
		}
		if at(p) == '.' {
			if length == 0 {
				return a, false
			}
			p -= length
			if pieceIndex > 6 {
				return a, false
			}
			seen := 0
			for at(p) != eof {
				v := -1
				if seen > 0 {
					if at(p) == '.' && seen < 4 {
						p++
					} else {
						return a, false
					}
				}
				if !asciiDigit(at(p)) {
					return a, false
				}
				for asciiDigit(at(p)) {
					n := int(at(p) - '0')
					if v == -1 {
						v = n
					} else if v == 0 {
						return a, false
					} else {
						v = v*10 + n
					}
					if v > 255 {
						return a, false
					}
					p++
				}
				a[pieceIndex] = a[pieceIndex]*0x100 + uint16(v)
				seen++
				if seen == 2 || seen == 4 {
					pieceIndex++
				}
			}
			if seen != 4 {
				return a, false
			}
			break
		} else if at(p) == ':' {
			p++
			if at(p) == eof {
				return a, false
			}
		} else if at(p) != eof {
			return a, false
		}
		a[pieceIndex] = uint16(value)
		pieceIndex++
	}
	if compress != -1 {
		swaps := pieceIndex - compress
		pieceIndex = 7
		for pieceIndex != 0 && swaps > 0 {
			a[pieceIndex], a[compress+swaps-1] = a[compress+swaps-1], a[pieceIndex]
			pieceIndex--
			swaps--
		}
	} else if pieceIndex != 8 {
		return a, false
	}
	return a, true
}

func ipv6Serialize(a [8]uint16) string {
	// the first longest run of two or more zero pieces is compressed
	best, bestLen := -1, 1
	for i := 0; i < 8; {
		if a[i] != 0 {
			i++
			continue
		}
		j := i
		for j < 8 && a[j] == 0 {
			j++
		}
		if j-i > bestLen {
			best, bestLen = i, j-i
		}
		i = j
	}
	var b strings.Builder
	ignore0 := false
	for i := 0; i < 8; i++ {
		if ignore0 && a[i] == 0 {
			continue
		}
		ignore0 = false
		if best == i {
			if i == 0 {
				b.WriteString("::")
			} else {
				b.WriteString(":")
			}
			ignore0 = true
			continue
		}
		b.WriteString(strconv.FormatUint(uint64(a[i]), 16))
		if i != 7 {
			b.WriteByte(':')
		}
	}
	return b.String()
}

// ------------------------------------------------------------------- the query and URI components

// formURLDecode is application/x-www-form-urlencoded parsing (URLSearchParams over a query): the name-value
// pairs in order.
func formURLDecode(s string) [][2]string {
	var out [][2]string
	for _, seq := range strings.Split(s, "&") {
		if seq == "" {
			continue
		}
		name, value := seq, ""
		if i := strings.IndexByte(seq, '='); i >= 0 {
			name, value = seq[:i], seq[i+1:]
		}
		name = strings.ReplaceAll(name, "+", " ")
		value = strings.ReplaceAll(value, "+", " ")
		out = append(out, [2]string{percentDecodeLossy(name), percentDecodeLossy(value)})
	}
	return out
}
