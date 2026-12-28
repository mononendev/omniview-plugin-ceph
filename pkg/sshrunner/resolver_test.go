package sshrunner

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
)

// fakeNames makes the lookup and the interfaces of the computer a table.
func fakeNames(t *testing.T, names map[string][]string, own ...string) {
	t.Helper()
	oldLookup, oldOwn := lookupNetIP, interfaceAddrs
	t.Cleanup(func() { lookupNetIP, interfaceAddrs = oldLookup, oldOwn })
	lookupNetIP = func(_ context.Context, host string) ([]netip.Addr, error) {
		list, ok := names[host]
		if !ok {
			return nil, errors.New("no such host")
		}
		var out []netip.Addr
		for _, s := range list {
			out = append(out, netip.MustParseAddr(s))
		}
		return out, nil
	}
	interfaceAddrs = func() ([]netip.Addr, error) {
		var out []netip.Addr
		for _, s := range own {
			out = append(out, netip.MustParseAddr(s))
		}
		return out, nil
	}
}

func directoryOf(t *testing.T, hosts ...string) (dirHosts map[string]string, unlisted string) {
	t.Helper()
	var nodes []connections.Node
	for i, h := range hosts {
		nodes = append(nodes, connections.Node{Name: "n" + string(rune('1'+i)), Host: h})
	}
	dir, err := resolver{spec: connections.Spec{File: "clusters.yaml"}, nodes: nodes}.Directory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for name, a := range dir.Nodes {
		out[name] = a.Host
	}
	return out, dir.Unlisted
}

// A node of the hosts list is refused when its name leads to this computer, whatever the name looks like; the name
// stays what the connection dials and trusts.
func TestHostsThatAreThisComputerAreNotDialled(t *testing.T) {
	fakeNames(t, map[string][]string{
		"127.1":              {"127.0.0.1"},
		"2130706433":         {"127.0.0.1"},
		"0x7f000001":         {"127.0.0.1"},
		"localhost":          {"::1", "127.0.0.1"},
		"myhost":             {"127.0.1.1"},
		"mapped":             {"::ffff:127.0.0.1"},
		"lan-alias":          {"10.9.8.7"},
		"half":               {"127.0.0.1", "192.0.2.7"},
		"pve1.example.org":   {"192.0.2.10"},
		"dual.example.org":   {"2001:db8::10", "192.0.2.11"},
		"unspecified-name":   {"0.0.0.0"},
		"unspecified-name-6": {"::"},
	}, "10.9.8.7", "192.0.2.99", "2001:db8::99")
	for _, tc := range []struct {
		host string
		want string // "" for refused
	}{
		{"127.1", ""}, {"2130706433", ""}, {"0x7f000001", ""}, {"localhost", ""}, {"myhost", ""}, {"mapped", ""},
		{"127.0.0.1", ""}, {"0.0.0.0", ""}, {"::", ""}, {"::1", ""}, {"::ffff:127.0.0.1", ""}, {"unspecified-name", ""}, {"unspecified-name-6", ""},
		{"lan-alias", ""},    // an address of an own interface, by name
		{"10.9.8.7", ""},     // and by address
		{"2001:db8::99", ""}, // an own IPv6 address
		{"half", "half"},     // one allowed address is enough: the name is dialled
		{"pve1.example.org", "pve1.example.org"},
		{"dual.example.org", "dual.example.org"},
		{"192.0.2.55", "192.0.2.55"},
		{"nxdomain.example.org", ""},
	} {
		got, unlisted := directoryOf(t, tc.host)
		if got["n1"] != tc.want {
			t.Errorf("%s: dialled %q, want %q", tc.host, got["n1"], tc.want)
		}
		if tc.want == "" && !strings.Contains(unlisted, tc.host) {
			t.Errorf("%s: the reason does not name the host: %q", tc.host, unlisted)
		}
	}
}

// The reason says what the address is and what to do, once for each node that is refused.
func TestReasonOfARefusedHostIsInWords(t *testing.T) {
	fakeNames(t, map[string][]string{"myhost": {"127.0.1.1"}, "lan-alias": {"10.9.8.7"}, "good.example.org": {"192.0.2.10"}}, "10.9.8.7")
	got, unlisted := directoryOf(t, "myhost", "lan-alias", "good.example.org")
	if got["n3"] != "good.example.org" || got["n1"] != "" || got["n2"] != "" {
		t.Fatalf("%v", got)
	}
	for _, want := range []string{"myhost", "127.0.1.1", "loopback", "lan-alias", "10.9.8.7", "interface", "ssh.nodes", "clusters.yaml"} {
		if !strings.Contains(unlisted, want) {
			t.Errorf("the reason lacks %q: %s", want, unlisted)
		}
	}
	if strings.Contains(unlisted, "good.example.org") {
		t.Errorf("a node that is fine is named as refused: %s", unlisted)
	}
}
