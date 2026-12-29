package cephcmd

import (
	"strconv"
	"strings"
)

// Release is a Ceph major release number.
type Release int

// Supported releases. Later releases are accepted as untested.
const (
	Reef     Release = 18
	Squid    Release = 19
	Tentacle Release = 20

	OldestSupported = Reef
	NewestTested    = Tentacle
)

var releaseNames = map[string]Release{
	"luminous": 12, "mimic": 13, "nautilus": 14, "octopus": 15, "pacific": 16, "quincy": 17,
	"reef": Reef, "squid": Squid, "tentacle": Tentacle, "umbrella": 21,
}

// String returns the lowercase release name, or the number when unknown.
func (r Release) String() string {
	for n, v := range releaseNames {
		if v == r {
			return n
		}
	}
	return strconv.Itoa(int(r))
}

// ParseReleaseName maps a release name ("reef", "squid", ...) to its number.
func ParseReleaseName(name string) (Release, bool) {
	r, ok := releaseNames[strings.ToLower(strings.TrimSpace(name))]
	return r, ok
}

// ParseVersionString reads the major release from a version line such as
// "ceph version 19.2.3 (c92aebb...) squid (stable)" or "19.2.3".
func ParseVersionString(s string) (Release, bool) {
	f := strings.Fields(s)
	for i, w := range f {
		if w == "version" && i+1 < len(f) {
			return majorOf(f[i+1])
		}
	}
	if len(f) == 1 {
		return majorOf(f[0])
	}
	return 0, false
}

func majorOf(v string) (Release, bool) {
	dot := strings.IndexByte(v, '.')
	if dot <= 0 {
		return 0, false
	}
	n, err := strconv.Atoi(v[:dot])
	if err != nil || n <= 0 || n > 1000 {
		return 0, false
	}
	return Release(n), true
}
