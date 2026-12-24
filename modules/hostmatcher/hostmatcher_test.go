// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package hostmatcher

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmbeddedIPv4(t *testing.T) {
	external := ParseHostMatchList("", "external")
	private := ParseHostMatchList("", "private")
	for addr, want := range map[string]struct{ external, private bool }{
		"2002:7f00:1::":        {false, false}, // 6to4 of 127.0.0.1
		"2002:a00:1::1":        {false, true},  // 6to4 of 10.0.0.1
		"2002:a9fe:a9fe::":     {false, false}, // 6to4 of 169.254.169.254
		"2002:808:808::":       {true, false},  // 6to4 of 8.8.8.8
		"64:ff9b::7f00:1":      {false, false}, // NAT64 of 127.0.0.1
		"64:ff9b::c0a8:101":    {false, true},  // NAT64 of 192.168.1.1
		"64:ff9b::a9fe:a9fe":   {false, false}, // NAT64 of 169.254.169.254
		"64:ff9b::808:808":     {true, false},  // NAT64 of 8.8.8.8
		"64:ff9b:1::808:808":   {false, true},  // NAT64 local-use: never external
		"::7f00:1":             {false, false}, // IPv4-compatible 127.0.0.1
		"::a00:1":              {false, true},  // IPv4-compatible 10.0.0.1
		"::808:808":            {true, false},  // IPv4-compatible 8.8.8.8
		"::ffff:10.0.0.1":      {false, true},  // IPv4-mapped
		"::1":                  {false, false},
		"::":                   {false, false},
		"2001:4860:4860::8888": {true, false},
		"2002:6440:1::":        {false, true},  // 6to4 of 100.64.0.1 (CGNAT)
		"64:ff9b::6440:1":      {false, true},  // NAT64 of 100.64.0.1
		"2002:e000:1::":        {false, false}, // 6to4 of 224.0.0.1 (multicast)
		"64:ff9b::ffff:ffff":   {false, false}, // NAT64 of 255.255.255.255
	} {
		ip := net.ParseIP(addr)
		require.NotNil(t, ip, addr)
		assert.Equal(t, want.external, external.MatchIPAddr(ip), "external %s", addr)
		assert.Equal(t, want.private, private.MatchIPAddr(ip), "private %s", addr)
		assert.Equal(t, want.external, external.MatchHostName(addr), "external host %s", addr)
	}
}

func TestHostOrIPMatchesList(t *testing.T) {
	type tc struct {
		host     string
		ip       net.IP
		expected bool
	}

	// for IPv6: "::1" is loopback, "fd00::/8" is private

	hl := ParseHostMatchList("", "private, External, *.myDomain.com, 169.254.1.0/24")

	test := func(cases []tc) {
		for _, c := range cases {
			assert.Equalf(t, c.expected, hl.MatchHostOrIP(c.host, c.ip), "case domain=%s, ip=%v, expected=%v", c.host, c.ip, c.expected)
		}
	}

	cases := []tc{
		{"", net.IPv4zero, false},
		{"", net.IPv6zero, false},

		{"", net.ParseIP("127.0.0.1"), false},
		{"127.0.0.1", nil, false},
		{"", net.ParseIP("::1"), false},

		{"", net.ParseIP("10.0.1.1"), true},
		{"10.0.1.1", nil, true},
		{"10.0.1.1:8080", nil, true},
		{"", net.ParseIP("192.168.1.1"), true},
		{"192.168.1.1", nil, true},
		{"", net.ParseIP("fd00::1"), true},
		{"fd00::1", nil, true},

		{"", net.ParseIP("8.8.8.8"), true},
		{"", net.ParseIP("1001::1"), true},

		{"mydomain.com", net.IPv4zero, false},
		{"sub.mydomain.com", net.IPv4zero, true},
		{"sub.mydomain.com:8080", net.IPv4zero, true},

		{"", net.ParseIP("169.254.1.1"), true},
		{"169.254.1.1", nil, true},
		{"", net.ParseIP("169.254.2.2"), false},
		{"169.254.2.2", nil, false},
	}
	test(cases)

	hl = ParseHostMatchList("", "loopback")
	cases = []tc{
		{"", net.IPv4zero, false},
		{"", net.ParseIP("127.0.0.1"), true},
		{"", net.ParseIP("10.0.1.1"), false},
		{"", net.ParseIP("192.168.1.1"), false},
		{"", net.ParseIP("8.8.8.8"), false},

		{"", net.ParseIP("::1"), true},
		{"", net.ParseIP("fd00::1"), false},
		{"", net.ParseIP("1000::1"), false},

		{"mydomain.com", net.IPv4zero, false},
	}
	test(cases)

	hl = ParseHostMatchList("", "private")
	cases = []tc{
		{"", net.IPv4zero, false},
		{"", net.ParseIP("127.0.0.1"), false},
		{"", net.ParseIP("10.0.1.1"), true},
		{"", net.ParseIP("192.168.1.1"), true},
		{"", net.ParseIP("8.8.8.8"), false},

		{"", net.ParseIP("::1"), false},
		{"", net.ParseIP("fd00::1"), true},
		{"", net.ParseIP("1000::1"), false},

		// CGNAT start, end, and just past boundaries on both sides
		{"", net.ParseIP("100.63.255.255"), false},
		{"", net.ParseIP("100.64.0.0"), true},
		{"", net.ParseIP("100.127.255.255"), true},
		{"", net.ParseIP("100.128.0.0"), false},

		{"mydomain.com", net.IPv4zero, false},
	}
	test(cases)

	hl = ParseHostMatchList("", "external")
	cases = []tc{
		{"", net.IPv4zero, false},
		{"", net.ParseIP("127.0.0.1"), false},
		{"", net.ParseIP("10.0.1.1"), false},
		{"", net.ParseIP("192.168.1.1"), false},
		{"", net.ParseIP("8.8.8.8"), true},

		// CGNAT start, end, and just past boundaries on both sides
		{"", net.ParseIP("100.63.255.255"), true},
		{"", net.ParseIP("100.64.0.0"), false},
		{"", net.ParseIP("100.127.255.255"), false},
		{"", net.ParseIP("100.128.0.0"), true},

		{"", net.ParseIP("::1"), false},
		{"", net.ParseIP("fd00::1"), false},
		{"", net.ParseIP("1000::1"), true},

		{"mydomain.com", net.IPv4zero, false},
	}
	test(cases)

	hl = ParseHostMatchList("", "*")
	cases = []tc{
		{"", net.IPv4zero, true},
		{"", net.ParseIP("127.0.0.1"), true},
		{"", net.ParseIP("10.0.1.1"), true},
		{"", net.ParseIP("192.168.1.1"), true},
		{"", net.ParseIP("8.8.8.8"), true},

		{"", net.ParseIP("::1"), true},
		{"", net.ParseIP("fd00::1"), true},
		{"", net.ParseIP("1000::1"), true},

		{"mydomain.com", net.IPv4zero, true},
	}
	test(cases)

	// built-in network names can be escaped (warping the first char with `[]`) to be used as a real host name
	// this mechanism is reversed for internal usage only (maybe for some rare cases), it's not supposed to be used by end users
	// a real user should never use loopback/private/external as their host names
	hl = ParseHostMatchList("", "loopback, [p]rivate")
	cases = []tc{
		{"loopback", nil, false},
		{"", net.ParseIP("127.0.0.1"), true},
		{"private", nil, true},
		{"", net.ParseIP("192.168.1.1"), false},
	}
	test(cases)

	hl = ParseSimpleMatchList("", "loopback, *.domain.com")
	cases = []tc{
		{"loopback", nil, true},
		{"", net.ParseIP("127.0.0.1"), false},
		{"sub.domain.com", nil, true},
		{"other.com", nil, false},
		{"", net.ParseIP("1.1.1.1"), false},
	}
	test(cases)

	hl = ParseSimpleMatchList("", "external")
	cases = []tc{
		{"", net.ParseIP("192.168.1.1"), false},
		{"", net.ParseIP("1.1.1.1"), false},
		{"external", nil, true},
	}
	test(cases)

	hl = ParseSimpleMatchList("", "")
	cases = []tc{
		{"", net.ParseIP("192.168.1.1"), false},
		{"", net.ParseIP("1.1.1.1"), false},
		{"external", nil, false},
	}
	test(cases)
}
