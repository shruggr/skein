package wallet

// validateCertificateIssuerUrl (validationHelpers.js) decides with `new URL(…)`: whether the text
// parses (WHATWG URL Standard, basic URL parser, no base), and then the parsed URL's protocol,
// credentials, query, fragment and hostname. This is that parser, as far as those answers need:
// every way it can fail, and the parts those checks read. Domains go to ASCII through UTS #46
// (golang.org/x/net/idna, Unicode 17) with the URL Standard's options.

import (
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"
)

type parsedURL struct {
	scheme             string
	username, password string
	host               string // serialized
	query, fragment    *string
}

var specialSchemes = map[string]bool{"ftp": true, "file": true, "http": true, "https": true, "ws": true, "wss": true}

const eof = -1

func asciiAlpha(c rune) bool    { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func asciiDigit(c rune) bool    { return c >= '0' && c <= '9' }
func asciiHexDigit(c rune) bool { return asciiDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }

// parseURL: nil when `new URL(s)` throws.
func parseURL(s string) *parsedURL {
	// strip leading and trailing C0 control or space; remove every ASCII tab or newline
	s = strings.TrimFunc(s, func(r rune) bool { return r <= 0x20 })
	in := []rune{}
	for _, r := range s {
		if r == '\t' || r == '\n' || r == '\r' {
			continue
		}
		in = append(in, r)
	}
	at := func(i int) rune {
		if i >= len(in) || i < 0 {
			return eof
		}
		return in[i]
	}
	u := &parsedURL{}
	special := false
	var buf []rune
	atSign, insideBrackets, passwordToken := false, false, false

	const (
		schemeStart = iota
		scheme
		specialAuthoritySlashes
		specialAuthorityIgnoreSlashes
		pathOrAuthority
		authority
		host
		port
		file
		fileSlash
		fileHost
		pathStart
		path
		opaquePath
		query
		fragment
	)
	state := schemeStart
	for p := 0; ; p++ {
		c := at(p)
		switch state {
		case schemeStart:
			if asciiAlpha(c) {
				buf = append(buf, c|0x20)
				state = scheme
			} else {
				return nil // no scheme, no base
			}
		case scheme:
			if asciiAlpha(c) || asciiDigit(c) || c == '+' || c == '-' || c == '.' {
				if asciiAlpha(c) {
					c |= 0x20
				}
				buf = append(buf, c)
			} else if c == ':' {
				u.scheme = string(buf)
				buf = nil
				special = specialSchemes[u.scheme]
				switch {
				case u.scheme == "file":
					state = file
				case special:
					state = specialAuthoritySlashes
				case at(p+1) == '/':
					state = pathOrAuthority
					p++
				default:
					state = opaquePath
				}
			} else {
				return nil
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
				state = path
				p--
			}
		case authority:
			if c == '@' {
				if atSign {
					buf = append([]rune("%40"), buf...)
				}
				atSign = true
				for _, cp := range buf {
					if cp == ':' && !passwordToken {
						passwordToken = true
						continue
					}
					if passwordToken {
						u.password += string(cp)
					} else {
						u.username += string(cp)
					}
				}
				buf = nil
			} else if c == eof || c == '/' || c == '?' || c == '#' || special && c == '\\' {
				if atSign && len(buf) == 0 {
					return nil
				}
				p -= len(buf) + 1
				buf = nil
				state = host
			} else {
				buf = append(buf, c)
			}
		case host:
			if c == ':' && !insideBrackets {
				if len(buf) == 0 {
					return nil
				}
				h, okh := parseHost(string(buf), !special)
				if !okh {
					return nil
				}
				u.host, buf, state = h, nil, port
			} else if c == eof || c == '/' || c == '?' || c == '#' || special && c == '\\' {
				p--
				if special && len(buf) == 0 {
					return nil
				}
				h, okh := parseHost(string(buf), !special)
				if !okh {
					return nil
				}
				u.host, buf, state = h, nil, pathStart
			} else {
				if c == '[' {
					insideBrackets = true
				}
				if c == ']' {
					insideBrackets = false
				}
				buf = append(buf, c)
			}
		case port:
			if asciiDigit(c) {
				buf = append(buf, c)
			} else if c == eof || c == '/' || c == '?' || c == '#' || special && c == '\\' {
				if len(buf) > 0 {
					n := 0
					for _, d := range buf {
						n = n*10 + int(d-'0')
						if n > 65535 {
							return nil
						}
					}
				}
				buf = nil
				state = pathStart
				p--
			} else {
				return nil
			}
		case file:
			u.host = ""
			if c == '/' || c == '\\' {
				state = fileSlash
			} else {
				state = path
				p--
			}
		case fileSlash:
			if c == '/' || c == '\\' {
				state = fileHost
			} else {
				state = path
				p--
			}
		case fileHost:
			if c == eof || c == '/' || c == '\\' || c == '?' || c == '#' {
				p--
				b := string(buf)
				if isWindowsDriveLetter(b) {
					state = path
				} else if b == "" {
					u.host, state = "", pathStart
				} else {
					h, okh := parseHost(b, false)
					if !okh {
						return nil
					}
					if h == "localhost" {
						h = ""
					}
					u.host, buf, state = h, nil, pathStart
				}
			} else {
				buf = append(buf, c)
			}
		case pathStart:
			switch {
			case special:
				state = path
				if c != '/' && c != '\\' {
					p--
				}
			case c == '?':
				e := ""
				u.query, state = &e, query
			case c == '#':
				e := ""
				u.fragment, state = &e, fragment
			case c != eof:
				state = path
				if c != '/' {
					p--
				}
			}
		case path:
			if c == '?' {
				e := ""
				u.query, state = &e, query
			} else if c == '#' {
				e := ""
				u.fragment, state = &e, fragment
			}
		case opaquePath:
			if c == '?' {
				e := ""
				u.query, state = &e, query
			} else if c == '#' {
				e := ""
				u.fragment, state = &e, fragment
			}
		case query:
			if c == eof {
				break
			}
			if c == '#' {
				e := ""
				u.fragment, state = &e, fragment
			} else {
				*u.query += string(c)
			}
		case fragment:
			if c != eof {
				*u.fragment += string(c)
			}
		}
		// "If after a run pointer points to the EOF code point, go to the next step."
		if p >= len(in) {
			return u
		}
	}
}

func isWindowsDriveLetter(s string) bool {
	r := []rune(s)
	return len(r) == 2 && asciiAlpha(r[0]) && (r[1] == ':' || r[1] == '|')
}

func forbiddenHost(r rune) bool {
	switch r {
	case 0, '\t', '\n', '\r', ' ', '#', '/', ':', '<', '>', '?', '@', '[', '\\', ']', '^', '|':
		return true
	}
	return false
}

func forbiddenDomain(r rune) bool { return forbiddenHost(r) || r <= 0x1F || r == '%' || r == 0x7F }

var uts46 = idna.New(idna.MapForLookup(), idna.Transitional(false), idna.CheckHyphens(false),
	idna.CheckJoiners(true), idna.BidiRule(), idna.StrictDomainName(false), idna.VerifyDNSLength(false))

// parseHost is the host parser: the serialized host, or false for failure.
func parseHost(input string, opaque bool) (string, bool) {
	if strings.HasPrefix(input, "[") {
		if !strings.HasSuffix(input, "]") || len(input) < 2 {
			return "", false
		}
		if !ipv6Valid([]rune(input[1 : len(input)-1])) {
			return "", false
		}
		return "[ipv6]", true // the serialization only matters for containing ':'
	}
	if opaque {
		for _, r := range input {
			if forbiddenHost(r) {
				return "", false
			}
		}
		return input, true
	}
	domain := percentDecodeLossy(input)
	ascii, okd := domainToASCII(domain)
	if !okd || ascii == "" {
		return "", false
	}
	for _, r := range ascii {
		if forbiddenDomain(r) {
			return "", false
		}
	}
	if endsInNumber(ascii) {
		v, okv := ipv4(ascii)
		if !okv {
			return "", false
		}
		return strconv.Itoa(int(v>>24)) + "." + strconv.Itoa(int(v>>16&255)) + "." + strconv.Itoa(int(v>>8&255)) + "." + strconv.Itoa(int(v&255)), true
	}
	return ascii, true
}

func percentDecodeLossy(s string) string {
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
	// UTF-8 decode without BOM: replacement, the BOM kept
	if len(out) >= 3 && out[0] == 0xEF && out[1] == 0xBB && out[2] == 0xBF {
		return "\uFEFF" + DecodeLossy(out[3:])
	}
	return DecodeLossy(out)
}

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
	// through (as an empty label). The labels as mapped — separators, ignored code points removed,
	// compatibility forms and case folded — are checked for it.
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
	_, okn := ipv4Number(last)
	return okn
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
		} // larger values stay larger than any accepted bound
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
		n, okn := ipv4Number(part)
		if !okn {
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

// ipv6Valid is the IPv6 parser's verdict.
func ipv6Valid(in []rune) bool {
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
			return false
		}
		p += 2
		pieceIndex++
		compress = pieceIndex
	}
	for at(p) != eof {
		if pieceIndex == 8 {
			return false
		}
		if at(p) == ':' {
			if compress != -1 {
				return false
			}
			p++
			pieceIndex++
			compress = pieceIndex
			continue
		}
		length := 0
		for length < 4 && asciiHexDigit(at(p)) {
			p++
			length++
		}
		if at(p) == '.' {
			if length == 0 {
				return false
			}
			p -= length
			if pieceIndex > 6 {
				return false
			}
			seen := 0
			for at(p) != eof {
				value := -1
				if seen > 0 {
					if at(p) == '.' && seen < 4 {
						p++
					} else {
						return false
					}
				}
				if !asciiDigit(at(p)) {
					return false
				}
				for asciiDigit(at(p)) {
					n := int(at(p) - '0')
					if value == -1 {
						value = n
					} else if value == 0 {
						return false
					} else {
						value = value*10 + n
					}
					if value > 255 {
						return false
					}
					p++
				}
				seen++
				if seen == 2 || seen == 4 {
					pieceIndex++
				}
			}
			if seen != 4 {
				return false
			}
			break
		} else if at(p) == ':' {
			p++
			if at(p) == eof {
				return false
			}
		} else if at(p) != eof {
			return false
		}
		pieceIndex++
	}
	if compress != -1 {
		// swaps only
	} else if pieceIndex != 8 {
		return false
	}
	return true
}

var dnsLabelRe = regexpMust(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
var dottedRe = regexpMust(`^\d+(?:\.\d+){0,3}$`)

// vCertifierURL is validateCertificateIssuerUrl's refusals.
func vCertifierURL(value string) *Error {
	if e := vStringLength(value, "certifierUrl", 1, 2048); e != nil {
		return e
	}
	if value != jsTrim(value) {
		return werrInvalid("certifierUrl", "an exact HTTPS URL without whitespace")
	}
	u := parseURL(value)
	if u == nil {
		return werrInvalid("certifierUrl", "an absolute HTTPS URL")
	}
	if u.scheme != "https" {
		return werrInvalid("certifierUrl", "an HTTPS URL")
	}
	if u.username != "" || u.password != "" {
		return werrInvalid("certifierUrl", "a URL without credentials")
	}
	if u.query != nil && *u.query != "" || u.fragment != nil && *u.fragment != "" {
		return werrInvalid("certifierUrl", "a URL without a query or fragment")
	}
	h := strings.ToLower(u.host)
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || h == "[::1]" || dottedRe.MatchString(h) || strings.Contains(h, ":") || strings.HasPrefix(h, "[") {
		return werrInvalid("certifierUrl", "a public DNS hostname")
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return werrInvalid("certifierUrl", "a public DNS hostname")
	}
	for _, l := range labels {
		if !dnsLabelRe.MatchString(l) {
			return werrInvalid("certifierUrl", "a public DNS hostname")
		}
	}
	return nil
}

func regexpMust(s string) *regexp.Regexp { return regexp.MustCompile(s) }

// uts46Ignored: the code points UTS #46 maps to nothing.
func uts46Ignored(r rune) bool {
	switch {
	case r == 0xAD, r == 0x34F, r >= 0x180B && r <= 0x180F, r == 0x200B, r == 0x2060, r == 0x2064,
		r >= 0xFE00 && r <= 0xFE0F, r == 0xFEFF, r >= 0x1BCA0 && r <= 0x1BCA3, r >= 0xE0100 && r <= 0xE01EF:
		return true
	}
	return false
}
