package cephcmd_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// FuzzDecoders feeds arbitrary bytes to every decoder: no panic, every
// failure is a KindMalformed *Error with a bounded, valid UTF-8 message
// that does not echo long runs of the input.
func FuzzDecoders(f *testing.F) {
	for _, rel := range releases {
		files, _ := filepath.Glob(filepath.Join("testdata", "fixtures", rel, "*.json"))
		for _, file := range files {
			b, err := os.ReadFile(file)
			if err != nil {
				f.Fatal(err)
			}
			if len(b) > 8<<10 {
				continue // large seeds make minimisation slow; small ones cover every decoder
			}
			f.Add(b)
		}
	}
	f.Add([]byte(`{"osds":[{"osd":1,"up":"1"}]}`))
	f.Add([]byte(`[{"pgid":"1.0","state":"active","up":[2147483647],"up_primary":-1,"acting":[],"acting_primary":-1}]`))
	f.Add([]byte(`{"fsid":"x","health":{"status":"HEALTH_OK","checks":{"A":{}}}}`))
	cmds := commands(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, c := range cmds {
			_, err := c.DecodeAny(data)
			if err == nil {
				continue
			}
			var e *cephcmd.Error
			if !errors.As(err, &e) || e.Kind != cephcmd.KindMalformed {
				t.Fatalf("%s: error is not malformed: %v", c.Name(), err)
			}
			msg := err.Error()
			if !utf8.ValidString(msg) {
				t.Fatalf("%s: invalid UTF-8 in error", c.Name())
			}
			if len(msg) > 4096 {
				t.Fatalf("%s: error of %d bytes", c.Name(), len(msg))
			}
			if len(data) >= 24 && utf8.Valid(data) && strings.Contains(msg, string(data)) {
				t.Fatalf("%s: error echoes the input", c.Name())
			}
		}
	})
}
