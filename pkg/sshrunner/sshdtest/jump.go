//go:build !windows

package sshdtest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Jump is a jump host on 127.0.0.1: an SSH server that only forwards TCP (direct-tcpip), for the client key of a
// cluster. It resolves the names of Names itself, as a jump host resolves names that only the network behind it knows.
type Jump struct {
	Port    int
	hostKey ssh.Signer
	names   map[string]string
}

// StartJump runs a jump host that accepts the client key of c and resolves each name of names to its address.
func (c *Cluster) StartJump(names map[string]string) *Jump {
	t := c.t
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	client := c.key.PublicKey().Marshal()
	config := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if !bytes.Equal(key.Marshal(), client) {
			return nil, errors.New("unknown key")
		}
		return &ssh.Permissions{}, nil
	}}
	config.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	j := &Jump{Port: ln.Addr().(*net.TCPAddr).Port, hostKey: signer, names: names}
	var wg sync.WaitGroup
	var mu sync.Mutex
	open := map[net.Conn]bool{}
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for conn := range open {
			_ = conn.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	wg.Go(func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			open[raw] = true
			mu.Unlock()
			wg.Go(func() { j.serve(raw, config, &wg, func(c net.Conn) { mu.Lock(); open[c] = true; mu.Unlock() }) })
		}
	})
	return j
}

// Address is how a jump list names the jump host: user@127.0.0.1:port.
func (j *Jump) Address(user string) string {
	return user + "@" + net.JoinHostPort("127.0.0.1", strconv.Itoa(j.Port))
}

// KnownHostsLine is the known_hosts line of the jump host.
func (j *Jump) KnownHostsLine() string {
	return knownhosts.Line([]string{knownhosts.Normalize(net.JoinHostPort("127.0.0.1", strconv.Itoa(j.Port)))}, j.hostKey.PublicKey())
}

func (j *Jump) serve(raw net.Conn, config *ssh.ServerConfig, wg *sync.WaitGroup, track func(net.Conn)) {
	conn, channels, requests, err := ssh.NewServerConn(raw, config)
	if err != nil {
		_ = raw.Close()
		return
	}
	defer func() { _ = conn.Close() }()
	go ssh.DiscardRequests(requests)
	for nc := range channels {
		var target struct {
			Host       string
			Port       uint32
			OriginHost string
			OriginPort uint32
		}
		if nc.ChannelType() != "direct-tcpip" || ssh.Unmarshal(nc.ExtraData(), &target) != nil {
			_ = nc.Reject(ssh.Prohibited, "only forwarding")
			continue
		}
		host := target.Host
		if address, ok := j.names[host]; ok {
			host = address
		}
		destination, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(target.Port))))
		if err != nil {
			_ = nc.Reject(ssh.ConnectionFailed, "unreachable")
			continue
		}
		track(destination)
		channel, channelRequests, err := nc.Accept()
		if err != nil {
			_ = destination.Close()
			continue
		}
		go ssh.DiscardRequests(channelRequests)
		wg.Go(func() { _, _ = io.Copy(channel, destination); _ = channel.Close() })
		wg.Go(func() { _, _ = io.Copy(destination, channel); _ = destination.Close() })
	}
}
