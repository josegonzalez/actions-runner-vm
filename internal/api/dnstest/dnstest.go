// Package dnstest lets tests choose the addresses of host names.
package dnstest

import (
	"context"
	"encoding/binary"
	"net"
	"strings"
	"testing"
)

// Use answers the lookups of the test with these addresses. For a name that is not in
// addresses, there is never an answer. Tests that use it cannot run in parallel.
func Use(t *testing.T, addresses map[string][]string) {
	t.Helper()
	server, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "udp", server.LocalAddr().String())
	}}
	t.Cleanup(func() {
		net.DefaultResolver = old
		_ = server.Close()
	})
	go func() {
		query := make([]byte, 1500)
		for {
			n, from, err := server.ReadFrom(query)
			if err != nil {
				return
			}
			if reply := answer(query[:n], addresses); reply != nil {
				_, _ = server.WriteTo(reply, from)
			}
		}
	}()
}

// answer returns the reply to a query with one question, or nil for an unknown name.
func answer(query []byte, addresses map[string][]string) []byte {
	const header = 12
	var labels []string
	end := header
	for query[end] != 0 {
		next := end + 1 + int(query[end])
		labels = append(labels, string(query[end+1:next]))
		end = next
	}
	kind := binary.BigEndian.Uint16(query[end+1:])
	end += 5 // The end of the name, the type and the class
	known, ok := addresses[strings.Join(labels, ".")]
	if !ok {
		return nil
	}

	var records []byte
	count := uint16(0)
	for _, address := range known {
		ip, recordType := net.ParseIP(address), uint16(28)
		if v4 := ip.To4(); v4 != nil {
			ip, recordType = v4, 1
		}
		if recordType != kind {
			continue
		}
		count++
		records = append(records, 0xc0, header) // The name of the question
		records = binary.BigEndian.AppendUint16(records, recordType)
		records = append(records, 0, 1, 0, 0, 0, 0) // The class, and no caching
		records = binary.BigEndian.AppendUint16(records, uint16(len(ip)))
		records = append(records, ip...)
	}
	reply := append([]byte{}, query[:2]...)
	reply = append(reply, 0x81, 0x80, 0, 1) // An answer without an error, and one question
	reply = binary.BigEndian.AppendUint16(reply, count)
	reply = append(reply, 0, 0, 0, 0)
	reply = append(reply, query[header:end]...)
	return append(reply, records...)
}
