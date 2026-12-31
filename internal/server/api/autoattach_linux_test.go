//go:build linux

package api

import (
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
)

func TestFreeVHCIPort(t *testing.T) {
	const status = "hub port sta spd dev      sockfd local_busid\n" +
		"hs  0000 006 003 00070001 000009 5-1\n" +
		"hs  0001 004 000 00000000 000000 0-0\n" +
		"ss  0008 004 000 00000000 000000 0-0\n"

	tests := map[string]struct {
		status  string
		speed   uint32
		want    int
		wantErr bool
	}{
		"skips used port":   {status: status, speed: 2, want: 1},
		"super speed hub":   {status: status, speed: 5, want: 8},
		"no matching port":  {status: "hs  0000 006 003 00070001 000009 5-1\n", speed: 3, wantErr: true},
		"empty port tables": {speed: 3, wantErr: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := freeVHCIPort(tt.status, tt.speed)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("got %d, %v; want %d, error %t", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestRequestImport(t *testing.T) {
	tests := map[string]struct {
		status uint32
		size   int
		want   uint32
		errMsg string
	}{
		"device":          {size: importReplyLen, want: 3},
		"refused":         {status: 1, errMsg: "refused"},
		"reply too short": {size: 100, errMsg: "read imported device"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close() //nolint:errcheck
			request := make(chan []byte, 1)
			go func() {
				defer server.Close() //nolint:errcheck
				got := make([]byte, 40)
				_, _ = io.ReadFull(server, got)
				request <- got
				reply := make([]byte, 8+tt.size)
				binary.BigEndian.PutUint32(reply[4:8], tt.status)
				if tt.size == importReplyLen {
					binary.BigEndian.PutUint32(reply[8+296:], tt.want)
				}
				_, _ = server.Write(reply)
			}()

			speed, err := requestImport(client, "7-1")
			if got := strings.TrimRight(string((<-request)[8:]), "\x00"); got != "7-1" {
				t.Fatalf("asked for %q", got)
			}
			if tt.errMsg == "" && (err != nil || speed != tt.want) {
				t.Fatalf("got %d, %v; want %d", speed, err, tt.want)
			}
			if tt.errMsg != "" && (err == nil || !strings.Contains(err.Error(), tt.errMsg)) {
				t.Fatalf("got error %v; want %q", err, tt.errMsg)
			}
		})
	}
}
