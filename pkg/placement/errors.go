package placement

import (
	"errors"
	"fmt"
)

// Reason identifies why the engine refuses a computation. The codes R1–R7 are
// those of docs/placement/SPEC.md section 1; the others extend the same rule
// ("exact or refuse") to inputs the specification does not define.
type Reason string

const (
	// ReasonLegacyBucketAlg (R1): a bucket reachable from the rule uses an
	// algorithm other than straw2 (uniform, list, tree, straw or an unknown name).
	ReasonLegacyBucketAlg Reason = "R1 bucket algorithm"
	// ReasonLocalFallback (R2): choose_local_fallback_tries > 0.
	ReasonLocalFallback Reason = "R2 choose_local_fallback_tries"
	// ReasonMSR (R3): MSR rule type (4, 5) or MSR step.
	ReasonMSR Reason = "R3 MSR rule"
	// ReasonBucketHash (R4): bucket hash other than rjenkins1.
	ReasonBucketHash Reason = "R4 bucket hash"
	// ReasonUnknownStep (R5): rule step with an unknown op or opcode.
	ReasonUnknownStep Reason = "R5 rule step"
	// ReasonInvalidMap (R6): pool type, missing rule, dangling bucket or
	// device, unknown type name, cycle or other malformed map content.
	ReasonInvalidMap Reason = "R6 invalid map"
	// ReasonECOptimizedTemp (R7): acting set of an EC-optimizations pool whose
	// PG has a pg_temp entry.
	ReasonECOptimizedTemp Reason = "R7 EC optimizations pg_temp"
	// ReasonUnknownRuleType: rule type other than 1, 3 (and 4, 5 which are R3).
	ReasonUnknownRuleType Reason = "unknown rule type"
	// ReasonObjectHash: pool object_hash other than 1 (linux) or 2 (rjenkins).
	ReasonObjectHash Reason = "unknown object_hash"
	// ReasonTunableRange: a tunable or set-step value outside the range the
	// specification defines (for example chooseleaf_vary_r > 32).
	ReasonTunableRange Reason = "tunable out of range"
	// ReasonLimit: input exceeds a configured resource limit.
	ReasonLimit Reason = "resource limit"
	// ReasonUnverifiedEdit: a derived snapshot edit whose effect in Ceph is
	// not specified (for example editing a map that has choose_args).
	ReasonUnverifiedEdit Reason = "unverified edit"
	// ReasonDataShards: the number of data shards of an erasure-coded pool is
	// unknown, or its code is not "any k of n" recoverable.
	ReasonDataShards Reason = "unknown data shards"
	// ReasonIncomparable: two snapshots cannot be compared PG by PG.
	ReasonIncomparable Reason = "incomparable"
	// ReasonStretchPool: the pool is a stretch pool (or the cluster is in
	// stretch mode); its availability depends on peering rules that the
	// engine does not model, so availability answers are refused.
	ReasonStretchPool Reason = "stretch pool"
	// ReasonInconsistentDumps: the osd crush dump, osd dump and osd tree do
	// not describe the same map (different epochs or a corrupted input).
	ReasonInconsistentDumps Reason = "inconsistent dumps"
)

// ErrUnsupported matches every *UnsupportedError with errors.Is.
var ErrUnsupported = errors.New("placement: unsupported")

// UnsupportedError is the typed refusal. Pool, Rule, Bucket and Item are set
// when they are known; otherwise they hold NoID.
type UnsupportedError struct {
	Reason Reason
	Pool   int64
	Rule   int64
	Bucket int64
	PG     string
	Detail string
}

// NoID marks an unset id field of UnsupportedError.
const NoID = int64(-1) << 62

func (e *UnsupportedError) Error() string {
	s := "placement: unsupported (" + string(e.Reason) + ")"
	if e.Pool != NoID {
		s += fmt.Sprintf(" pool %d", e.Pool)
	}
	if e.Rule != NoID {
		s += fmt.Sprintf(" rule %d", e.Rule)
	}
	if e.Bucket != NoID {
		s += fmt.Sprintf(" bucket %d", e.Bucket)
	}
	if e.PG != "" {
		s += " pg " + e.PG
	}
	if e.Detail != "" {
		s += ": " + e.Detail
	}
	return s
}

// Is reports whether target is ErrUnsupported.
func (e *UnsupportedError) Is(target error) bool { return target == ErrUnsupported }

func unsupported(r Reason, format string, args ...any) *UnsupportedError {
	return &UnsupportedError{Reason: r, Pool: NoID, Rule: NoID, Bucket: NoID, Detail: fmt.Sprintf(format, args...)}
}

// withPool returns a copy of err (if it is an *UnsupportedError) naming pool.
func withPool(err error, pool int64) error {
	var ue *UnsupportedError
	if errors.As(err, &ue) {
		c := *ue
		c.Pool = pool
		return &c
	}
	return err
}

// DecodeError reports malformed JSON input. Path is a JSON-pointer-like
// location such as "buckets[3].items[0].weight".
type DecodeError struct {
	Doc  string // "osd crush dump", "osd dump" or "osd tree"
	Path string
	Msg  string
}

func (e *DecodeError) Error() string {
	if e.Path == "" {
		return fmt.Sprintf("placement: %s: %s", e.Doc, e.Msg)
	}
	return fmt.Sprintf("placement: %s: %s: %s", e.Doc, e.Path, e.Msg)
}

// ErrNotFound is returned for unknown pools, OSDs, buckets or rules named by
// the caller.
var ErrNotFound = errors.New("placement: not found")
