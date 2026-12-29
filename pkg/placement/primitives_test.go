package placement

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

const vectorDir = "testdata/vectors"

func loadJSON(t testing.TB, rel string, v any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(vectorDir, rel))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
}

func readVector(t testing.TB, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(vectorDir, rel))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A-01, A-02
func TestHashVectors(t *testing.T) {
	var v struct {
		CrushHash32 []struct {
			N   int      `json:"n"`
			In  []uint32 `json:"in_"`
			Out uint32   `json:"out"`
		} `json:"crush_hash32"`
		StrHash []struct {
			Hex      string `json:"bytes_hex"`
			Rjenkins uint32 `json:"rjenkins"`
			Linux    uint32 `json:"linux"`
		} `json:"str_hash"`
	}
	loadJSON(t, "intermediate/hash.json", &v)
	if len(v.CrushHash32) != 130 || len(v.StrHash) != 79 {
		t.Fatalf("vector counts %d %d", len(v.CrushHash32), len(v.StrHash))
	}
	for _, c := range v.CrushHash32 {
		var got uint32
		in := c.In
		switch c.N {
		case 1:
			got = hash1(in[0])
		case 2:
			got = hash2(in[0], in[1])
		case 3:
			got = hash3(in[0], in[1], in[2])
		case 4:
			got = hash4(in[0], in[1], in[2], in[3])
		case 5:
			got = hash5(in[0], in[1], in[2], in[3], in[4])
		default:
			t.Fatalf("n=%d", c.N)
		}
		if got != c.Out {
			t.Errorf("H%d%v = %d, want %d", c.N, in, got, c.Out)
		}
	}
	for _, c := range v.StrHash {
		b, err := hex.DecodeString(c.Hex)
		if err != nil {
			t.Fatal(err)
		}
		if got := strHashRjenkins(b); got != c.Rjenkins {
			t.Errorf("rjenkins(%q) = %d, want %d", c.Hex, got, c.Rjenkins)
		}
		if got := strHashLinux(b); got != c.Linux {
			t.Errorf("linux(%q) = %d, want %d", c.Hex, got, c.Linux)
		}
	}
	// SPEC 4 examples.
	for _, ex := range []struct{ got, want uint32 }{
		{hash2(1, 2), 3079532188}, {hash3(1, 2, 3), 1935332395}, {hash3(0, 0, 0), 2050749362},
		{hash2(0, 0), 430787817}, {hash1(0), 398764043}, {hash4(1, 2, 3, 4), 1768759062},
		{hash5(1, 2, 3, 4, 5), 1262657953},
	} {
		if ex.got != ex.want {
			t.Errorf("got %d want %d", ex.got, ex.want)
		}
	}
}

func sha256U64(vals []uint64) string {
	h := sha256.New()
	var b [8]byte
	for _, v := range vals {
		binary.LittleEndian.PutUint64(b[:], v)
		h.Write(b[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// A-04
func TestLnVectors(t *testing.T) {
	var v struct {
		All    string      `json:"sha256_of_all_65536_values_as_little_endian_uint64"`
		RH     string      `json:"sha256_RH"`
		LH     string      `json:"sha256_LH"`
		LL     string      `json:"sha256_LL"`
		Values [][2]uint64 `json:"values"`
	}
	loadJSON(t, "intermediate/ln.json", &v)
	tab, err := lnTablesOnce()
	if err != nil {
		t.Fatal(err)
	}
	if got := sha256U64(tab.rh[:]); got != v.RH {
		t.Errorf("RH sha256 %s want %s", got, v.RH)
	}
	if got := sha256U64(tab.lh[:]); got != v.LH {
		t.Errorf("LH sha256 %s want %s", got, v.LH)
	}
	if got := sha256U64(tab.ll[:]); got != v.LL {
		t.Errorf("LL sha256 %s want %s", got, v.LL)
	}
	if got := sha256U64(tab.all[:]); got != v.All {
		t.Errorf("all sha256 %s want %s", got, v.All)
	}
	if len(v.Values) != 296 {
		t.Fatalf("%d values", len(v.Values))
	}
	for _, p := range v.Values {
		if got := tab.all[p[0]]; got != p[1] {
			t.Errorf("ln(%d) = %d want %d", p[0], got, p[1])
		}
	}
	for _, ex := range [][2]uint64{{0, 0}, {1, 17592186044416}, {2, 27882955186109}, {3, 35184372088832},
		{255, 140737488355328}, {256, 140836779814266}, {32768, 263883565195424},
		{65534, 281474932780304}, {65535, 281474708275200}} {
		if got := tab.all[ex[0]]; got != ex[1] {
			t.Errorf("ln(%d) = %d want %d", ex[0], got, ex[1])
		}
	}
}

func TestHash3x2(t *testing.T) {
	for i := range uint32(100000) {
		a, b0, b1, c := i*2654435761, i^0xdeadbeef, i*7, i>>3
		h0, h1 := hash3x2(a, b0, b1, c)
		if h0 != hash3(a, b0, c) || h1 != hash3(a, b1, c) {
			t.Fatalf("hash3x2 differs at %d", i)
		}
	}
}
