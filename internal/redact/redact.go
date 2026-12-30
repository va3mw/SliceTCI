// Package redact removes private details from text that will be made public,
// keeping what helps to find a fault: the same address always gets the same
// label, and addresses on one network can be told from those on another.
package redact

import (
	"cmp"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

type Redactor struct {
	labels map[netip.Addr]string
	nets   map[netip.Prefix]*network
	public int
	words  []word
}

type network struct{ number, devices int }

type word struct {
	re    *regexp.Regexp
	label string
}

func New() *Redactor {
	return &Redactor{labels: map[netip.Addr]string{}, nets: map[netip.Prefix]*network{}}
}

// Address gives a known address a clearer label, such as "this PC".
func (r *Redactor) Address(addr, name string) {
	if ip, err := netip.ParseAddr(addr); err == nil {
		r.label(ip.Unmap(), name)
	}
}

// Word replaces a known private value wherever it appears. Values under three
// characters are ignored: they would match inside ordinary words.
func (r *Redactor) Word(value, label string) {
	value = strings.TrimSpace(value)
	if len([]rune(value)) < 3 {
		return
	}
	q := regexp.QuoteMeta(value)
	// Whole words only, where the value starts or ends with a letter or digit.
	if wordChar.MatchString(value[:1]) {
		q = `\b` + q
	}
	if wordChar.MatchString(value[len(value)-1:]) {
		q += `\b`
	}
	r.words = append(r.words, word{regexp.MustCompile(`(?i)` + q), "[" + label + "]"})
	// Longest first, so a value is not broken up by a shorter one inside it.
	slices.SortStableFunc(r.words, func(a, b word) int { return cmp.Compare(len(b.re.String()), len(a.re.String())) })
}

var (
	wordChar = regexp.MustCompile(`^[0-9A-Za-z_]$`)
	email    = regexp.MustCompile(`[\w.+%-]+@[\w-]+(\.[\w-]+)+`)
	serial   = regexp.MustCompile(`\b\d{4}-\d{4}-\d{4}-\d{4}\b`)
	userDir  = regexp.MustCompile(`(?i)([\\/]Users[\\/]+)[^\\/\r\n"]+`)
	ipv4     = regexp.MustCompile(`(?i)(\bversion )?\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	ipv6     = regexp.MustCompile(`(?i)[0-9a-f]*:[0-9a-f:]*:[0-9a-f:.]*`)
	secret   = regexp.MustCompile(`[A-Za-z0-9_-]{32,}(?:\.[A-Za-z0-9_-]+)*`) // sign-in keys, certificate hashes
	// Logs also name radios seen before, that the program no longer knows.
	radio    = regexp.MustCompile(`\b((?:FLEX|AU|ML)-\w+ )"[^"]*"`)
	callsign = regexp.MustCompile(`\b(?:[A-Z]{1,2}|[A-Z]\d|\d[A-Z])\d[A-Z]{2,4}\b`)
	mac      = regexp.MustCompile(`(?i)\b[0-9a-f]{2}(?:[:-][0-9a-f]{2}){5}\b`)
)

// Text returns s with private details replaced by labels in square brackets.
func (r *Redactor) Text(s string) string {
	s = email.ReplaceAllString(s, "[email]")
	s = userDir.ReplaceAllString(s, "${1}[user]")
	for _, w := range r.words {
		s = w.re.ReplaceAllLiteralString(s, w.label)
	}
	s = radio.ReplaceAllString(s, `${1}"[radio name]"`)
	s = callsign.ReplaceAllString(s, "[callsign]")
	s = serial.ReplaceAllString(s, "[serial]")
	s = mac.ReplaceAllString(s, "[hardware address]")
	s = secret.ReplaceAllString(s, "[long code]")
	s = ipv6.ReplaceAllStringFunc(s, r.address)
	return ipv4.ReplaceAllStringFunc(s, r.address)
}

func (r *Redactor) address(s string) string {
	ip, err := netip.ParseAddr(s)
	if err != nil {
		return s // a time or a version, such as "version 1.4.0.0"
	}
	return r.label(ip.Unmap(), "")
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10") // also used by Tailscale

func (r *Redactor) label(ip netip.Addr, name string) string {
	if ip.IsLoopback() || ip.IsUnspecified() {
		return ip.String()
	}
	if l, ok := r.labels[ip]; ok {
		return l
	}
	var l string
	if ip.IsPrivate() || ip.IsLinkLocalUnicast() || cgnat.Contains(ip) {
		bits := 24
		if ip.Is6() {
			bits = 64
		}
		p, _ := ip.Prefix(bits)
		n := r.nets[p]
		if n == nil {
			n = &network{number: len(r.nets) + 1}
			r.nets[p] = n
		}
		if name == "" {
			n.devices++
			name = fmt.Sprintf("device %d", n.devices)
		}
		l = fmt.Sprintf("[network %d, %s]", n.number, name)
	} else {
		if name == "" {
			r.public++
			name = fmt.Sprintf("public address %d", r.public)
		}
		l = "[" + name + "]"
	}
	r.labels[ip] = l
	return l
}
