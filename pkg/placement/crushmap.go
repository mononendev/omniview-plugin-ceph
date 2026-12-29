package placement

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Limits that bound memory and work for hostile input. The largest known
// clusters are far below them.
const (
	maxDevices     = 1 << 17 // device slots (OSD ids)
	maxBucketIndex = 1 << 18 // bucket ids -1 .. -2^18
	maxRuleSteps   = 1 << 8
	maxResult      = 64    // largest pool size / result_max accepted
	maxTries       = 10000 // largest choose_total_tries + 1, set_choose_tries, set_chooseleaf_tries
)

// NoOSD is the hole marker (0x7fffffff) used in raw, up and acting sets of
// erasure-coded pools and in CRUSH results.
const NoOSD int32 = 0x7fffffff

// undef is an internal slot marker of the positional selection; it never
// escapes the mapper.
const undef int32 = 0x7ffffffe

// CrushMap is a validated, immutable CRUSH map decoded from `osd crush dump`.
// It is safe for concurrent use.
type CrushMap struct {
	maxDevices  int32
	deviceNames []string
	deviceClass []string
	buckets     []*bucket // index -1-id; nil where no bucket exists
	typeByName  map[string]int32
	typeName    map[int32]string
	rules       map[int64]*rule
	tun         tunables
	chooseArgs  map[int64]*chooseArgSet
}

type bucket struct {
	id      int32
	name    string
	typ     int32
	alg     string
	hash    string
	items   []int32
	weights []uint32
}

func (b *bucket) clone() *bucket {
	c := *b
	c.items = append([]int32(nil), b.items...)
	c.weights = append([]uint32(nil), b.weights...)
	return &c
}

type tunables struct {
	localTries    int64
	localFallback int64
	totalTries    int64
	descendOnce   int64
	varyR         int64
	stable        int64
}

type chooseArgSet struct {
	byBucket    map[int32]*bucketArgs // by bucket id; memory proportional to the input
	approximate bool                  // a weight_set entry >= 256.0 (float32 rounding)
}

type bucketArgs struct {
	weightSets [][]uint32
	ids        []int32
}

type stepOp uint8

const (
	opNoop stepOp = iota
	opTake
	opEmit
	opChooseFirstN
	opChooseIndep
	opChooseLeafFirstN
	opChooseLeafIndep
	opSetChooseTries
	opSetChooseLeafTries
	opSetLocalTries
	opSetLocalFallback
	opSetVaryR
	opSetStable
)

type step struct {
	op  stepOp
	arg int32 // take: item; choose: num; set: value
	typ int32 // choose: type id
}

type rule struct {
	id    int64
	name  string
	typ   int64
	steps []step
	// decodeErr is a refusal found in the rule itself (type, steps); err is
	// decodeErr or a refusal of the buckets it reaches. nil: can be evaluated.
	decodeErr error
	err       error
}

// ---- JSON shapes ---------------------------------------------------------

type crushDumpJSON struct {
	Devices    *[]deviceJSON               `json:"devices"`
	Types      *[]typeJSON                 `json:"types"`
	Buckets    *[]bucketJSON               `json:"buckets"`
	Rules      *[]ruleJSON                 `json:"rules"`
	Tunables   *tunablesJSON               `json:"tunables"`
	ChooseArgs *map[string][]chooseArgJSON `json:"choose_args"`
}

type deviceJSON struct {
	ID    *int32  `json:"id"`
	Name  *string `json:"name"`
	Class string  `json:"class"`
}

type typeJSON struct {
	TypeID *int32  `json:"type_id"`
	Name   *string `json:"name"`
}

type bucketJSON struct {
	ID     *int32            `json:"id"`
	Name   *string           `json:"name"`
	TypeID *int32            `json:"type_id"`
	Alg    *string           `json:"alg"`
	Hash   *string           `json:"hash"`
	Items  *[]bucketItemJSON `json:"items"`
}

type bucketItemJSON struct {
	ID     *int32  `json:"id"`
	Weight *uint32 `json:"weight"`
	Pos    *int    `json:"pos"`
}

type ruleJSON struct {
	RuleID   *int64      `json:"rule_id"`
	RuleName string      `json:"rule_name"`
	Type     *int64      `json:"type"`
	Steps    *[]stepJSON `json:"steps"`
}

type stepJSON struct {
	Op     *string `json:"op"`
	Opcode *int64  `json:"opcode"`
	Arg1   *int64  `json:"arg1"`
	Item   *int64  `json:"item"`
	Num    *int64  `json:"num"`
	Type   *string `json:"type"`
}

type tunablesJSON struct {
	ChooseLocalTries         *int64 `json:"choose_local_tries"`
	ChooseLocalFallbackTries *int64 `json:"choose_local_fallback_tries"`
	ChooseTotalTries         *int64 `json:"choose_total_tries"`
	ChooseleafDescendOnce    *int64 `json:"chooseleaf_descend_once"`
	ChooseleafVaryR          *int64 `json:"chooseleaf_vary_r"`
	ChooseleafStable         *int64 `json:"chooseleaf_stable"`
}

type chooseArgJSON struct {
	BucketID  *int32       `json:"bucket_id"`
	WeightSet *[][]float64 `json:"weight_set"`
	IDs       *[]int32     `json:"ids"`
}

const docCrush = "osd crush dump"

func crushErr(path, format string, args ...any) error {
	return &DecodeError{Doc: docCrush, Path: path, Msg: fmt.Sprintf(format, args...)}
}

// ParseCrushMap decodes and validates the JSON of `ceph osd crush dump`
// (or `crushtool --dump -f json`). Unknown keys are ignored. Malformed or
// missing required fields return a *DecodeError. Content the engine cannot
// evaluate exactly (legacy bucket algorithms, MSR rules, unknown steps…) does
// not fail decoding: it is recorded per rule and reported as an
// *UnsupportedError when a rule or pool that depends on it is evaluated.
func ParseCrushMap(data []byte) (*CrushMap, error) {
	var d crushDumpJSON
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, &DecodeError{Doc: docCrush, Msg: err.Error()}
	}
	switch {
	case d.Devices == nil:
		return nil, crushErr("devices", "missing")
	case d.Types == nil:
		return nil, crushErr("types", "missing")
	case d.Buckets == nil:
		return nil, crushErr("buckets", "missing")
	case d.Rules == nil:
		return nil, crushErr("rules", "missing")
	case d.Tunables == nil:
		return nil, crushErr("tunables", "missing")
	case d.ChooseArgs == nil:
		return nil, crushErr("choose_args", "missing")
	}
	m := &CrushMap{
		typeByName: map[string]int32{},
		typeName:   map[int32]string{},
		rules:      map[int64]*rule{},
		chooseArgs: map[int64]*chooseArgSet{},
	}
	if err := m.decodeDevices(*d.Devices); err != nil {
		return nil, err
	}
	for i, t := range *d.Types {
		p := fmt.Sprintf("types[%d]", i)
		if t.TypeID == nil || t.Name == nil {
			return nil, crushErr(p, "type_id and name are required")
		}
		if *t.TypeID < 0 {
			return nil, crushErr(p, "negative type_id %d", *t.TypeID)
		}
		if _, dup := m.typeName[*t.TypeID]; dup {
			return nil, crushErr(p, "duplicate type_id %d", *t.TypeID)
		}
		if _, dup := m.typeByName[*t.Name]; dup {
			return nil, crushErr(p, "duplicate type name %q", *t.Name)
		}
		m.typeName[*t.TypeID] = *t.Name
		m.typeByName[*t.Name] = *t.TypeID
	}
	if err := m.decodeBuckets(*d.Buckets); err != nil {
		return nil, err
	}
	if err := m.decodeTunables(d.Tunables); err != nil {
		return nil, err
	}
	if err := m.decodeChooseArgs(*d.ChooseArgs); err != nil {
		return nil, err
	}
	for i, rj := range *d.Rules {
		r, err := m.decodeRule(i, rj)
		if err != nil {
			return nil, err
		}
		if _, dup := m.rules[r.id]; dup {
			return nil, crushErr(fmt.Sprintf("rules[%d]", i), "duplicate rule_id %d", r.id)
		}
		m.rules[r.id] = r
	}
	m.validateRules()
	return m, nil
}

func (m *CrushMap) decodeDevices(devs []deviceJSON) error {
	if len(devs) > maxDevices {
		return crushErr("devices", "%d devices exceed the limit %d", len(devs), maxDevices)
	}
	m.maxDevices = int32(len(devs))
	m.deviceNames = make([]string, len(devs))
	m.deviceClass = make([]string, len(devs))
	seen := make([]bool, len(devs))
	for i, dv := range devs {
		p := fmt.Sprintf("devices[%d]", i)
		if dv.ID == nil || dv.Name == nil {
			return crushErr(p, "id and name are required")
		}
		id := *dv.ID
		// max_devices = len(devices) = highest id + 1: ids must be 0..n-1.
		if id < 0 || id >= m.maxDevices {
			return crushErr(p, "device id %d outside 0..%d (device list must be dense)", id, m.maxDevices-1)
		}
		if seen[id] {
			return crushErr(p, "duplicate device id %d", id)
		}
		seen[id] = true
		m.deviceNames[id] = *dv.Name
		m.deviceClass[id] = dv.Class
	}
	return nil
}

func (m *CrushMap) decodeBuckets(bs []bucketJSON) error {
	maxIdx := -1
	for i, b := range bs {
		if b.ID == nil {
			return crushErr(fmt.Sprintf("buckets[%d]", i), "id is required")
		}
		if *b.ID >= 0 {
			return crushErr(fmt.Sprintf("buckets[%d]", i), "bucket id %d is not negative", *b.ID)
		}
		idx := int(-1 - int64(*b.ID))
		if idx >= maxBucketIndex {
			return crushErr(fmt.Sprintf("buckets[%d]", i), "bucket id %d below the limit %d", *b.ID, -maxBucketIndex)
		}
		maxIdx = max(maxIdx, idx)
	}
	m.buckets = make([]*bucket, maxIdx+1)
	for i, b := range bs {
		p := fmt.Sprintf("buckets[%d]", i)
		if b.Name == nil || b.TypeID == nil || b.Alg == nil || b.Hash == nil || b.Items == nil {
			return crushErr(p, "id, name, type_id, alg, hash and items are required")
		}
		idx := -1 - int(*b.ID)
		if m.buckets[idx] != nil {
			return crushErr(p, "duplicate bucket id %d", *b.ID)
		}
		nb := &bucket{
			id:      *b.ID,
			name:    *b.Name,
			typ:     *b.TypeID,
			alg:     *b.Alg,
			hash:    *b.Hash,
			items:   make([]int32, len(*b.Items)),
			weights: make([]uint32, len(*b.Items)),
		}
		for j, it := range *b.Items {
			ip := fmt.Sprintf("%s.items[%d]", p, j)
			if it.ID == nil || it.Weight == nil {
				return crushErr(ip, "id and weight are required")
			}
			if it.Pos != nil && *it.Pos != j {
				return crushErr(ip, "pos %d differs from array position %d", *it.Pos, j)
			}
			nb.items[j] = *it.ID
			nb.weights[j] = *it.Weight
		}
		m.buckets[idx] = nb
	}
	return nil
}

func (m *CrushMap) decodeTunables(t *tunablesJSON) error {
	fields := []struct {
		name string
		v    *int64
		dst  *int64
	}{
		{"choose_local_tries", t.ChooseLocalTries, &m.tun.localTries},
		{"choose_local_fallback_tries", t.ChooseLocalFallbackTries, &m.tun.localFallback},
		{"choose_total_tries", t.ChooseTotalTries, &m.tun.totalTries},
		{"chooseleaf_descend_once", t.ChooseleafDescendOnce, &m.tun.descendOnce},
		{"chooseleaf_vary_r", t.ChooseleafVaryR, &m.tun.varyR},
		{"chooseleaf_stable", t.ChooseleafStable, &m.tun.stable},
	}
	for _, f := range fields {
		if f.v == nil {
			return crushErr("tunables."+f.name, "missing")
		}
		if *f.v < 0 || *f.v > math.MaxInt32 {
			return crushErr("tunables."+f.name, "value %d out of range", *f.v)
		}
		*f.dst = *f.v
	}
	return nil
}

func (m *CrushMap) decodeChooseArgs(ca map[string][]chooseArgJSON) error {
	for key, list := range ca {
		p := fmt.Sprintf("choose_args[%q]", key)
		k, err := strconv.ParseInt(key, 10, 64)
		if err != nil {
			// The text compiler prints the default key as 2^64-1.
			if u, uerr := strconv.ParseUint(key, 10, 64); uerr == nil && u == math.MaxUint64 {
				k = -1
			} else {
				return crushErr(p, "key is not an integer")
			}
		}
		if _, dup := m.chooseArgs[k]; dup {
			return crushErr(p, "duplicate key %d", k)
		}
		set := &chooseArgSet{byBucket: map[int32]*bucketArgs{}}
		for i, e := range list {
			ep := fmt.Sprintf("%s[%d]", p, i)
			if e.BucketID == nil {
				return crushErr(ep, "bucket_id is required")
			}
			b := m.bucket(*e.BucketID)
			if b == nil {
				return crushErr(ep, "bucket %d does not exist", *e.BucketID)
			}
			if _, dup := set.byBucket[*e.BucketID]; dup {
				return crushErr(ep, "duplicate entry for bucket %d", *e.BucketID)
			}
			ba := &bucketArgs{}
			if e.WeightSet != nil {
				for pi, pos := range *e.WeightSet {
					if len(pos) != len(b.items) {
						return crushErr(fmt.Sprintf("%s.weight_set[%d]", ep, pi), "%d weights for %d items", len(pos), len(b.items))
					}
					ws := make([]uint32, len(pos))
					for j, f := range pos {
						if math.IsNaN(f) || f < 0 || f*65536 > math.MaxUint32 {
							return crushErr(fmt.Sprintf("%s.weight_set[%d][%d]", ep, pi, j), "weight %v out of range", f)
						}
						if f >= 256 {
							set.approximate = true
						}
						ws[j] = uint32(math.Round(f * 65536))
					}
					ba.weightSets = append(ba.weightSets, ws)
				}
			}
			if e.IDs != nil {
				if len(*e.IDs) != len(b.items) {
					return crushErr(ep+".ids", "%d ids for %d items", len(*e.IDs), len(b.items))
				}
				ba.ids = append([]int32(nil), *e.IDs...)
			}
			if len(ba.weightSets) == 0 && ba.ids == nil {
				continue
			}
			set.byBucket[*e.BucketID] = ba
		}
		m.chooseArgs[k] = set
	}
	return nil
}

var stepNames = map[string]stepOp{
	"noop":                            opNoop,
	"take":                            opTake,
	"emit":                            opEmit,
	"choose_firstn":                   opChooseFirstN,
	"choose_indep":                    opChooseIndep,
	"chooseleaf_firstn":               opChooseLeafFirstN,
	"chooseleaf_indep":                opChooseLeafIndep,
	"set_choose_tries":                opSetChooseTries,
	"set_chooseleaf_tries":            opSetChooseLeafTries,
	"set_choose_local_tries":          opSetLocalTries,
	"set_choose_local_fallback_tries": opSetLocalFallback,
	"set_chooseleaf_vary_r":           opSetVaryR,
	"set_chooseleaf_stable":           opSetStable,
}

var msrStepNames = map[string]bool{"choosemsr": true, "set_msr_descents": true, "set_msr_collision_tries": true}

// Opcode-only steps (JSON_INPUTS.md 1, questions.md Q1): only 0 and 10..13
// are defined in that form; 14..16 are MSR.
var opcodeSteps = map[int64]stepOp{
	0:  opNoop,
	10: opSetLocalTries,
	11: opSetLocalFallback,
	12: opSetVaryR,
	13: opSetStable,
}

func (m *CrushMap) decodeRule(i int, rj ruleJSON) (*rule, error) {
	p := fmt.Sprintf("rules[%d]", i)
	if rj.RuleID == nil || rj.Type == nil || rj.Steps == nil {
		return nil, crushErr(p, "rule_id, type and steps are required")
	}
	if len(*rj.Steps) > maxRuleSteps {
		return nil, crushErr(p, "%d steps exceed the limit %d", len(*rj.Steps), maxRuleSteps)
	}
	r := &rule{id: *rj.RuleID, name: rj.RuleName, typ: *rj.Type}
	refuse := func(reason Reason, format string, args ...any) {
		if r.decodeErr == nil {
			e := unsupported(reason, format, args...)
			e.Rule = r.id
			r.decodeErr = e
		}
	}
	switch r.typ {
	case 1, 3:
	case 4, 5:
		refuse(ReasonMSR, "rule %q has MSR type %d", r.name, r.typ)
	default:
		refuse(ReasonUnknownRuleType, "rule %q has type %d", r.name, r.typ)
	}
	for j, sj := range *rj.Steps {
		sp := fmt.Sprintf("%s.steps[%d]", p, j)
		var op stepOp
		var arg *int64
		switch {
		case sj.Op != nil:
			o, ok := stepNames[*sj.Op]
			if !ok {
				if msrStepNames[*sj.Op] {
					refuse(ReasonMSR, "rule %q step %d is %q", r.name, j, *sj.Op)
				} else {
					refuse(ReasonUnknownStep, "rule %q step %d has unknown op %q", r.name, j, *sj.Op)
				}
				continue
			}
			op = o
			if op == opTake {
				arg = sj.Item
			} else {
				arg = sj.Num
			}
		case sj.Opcode != nil:
			o, ok := opcodeSteps[*sj.Opcode]
			if !ok {
				if *sj.Opcode >= 14 && *sj.Opcode <= 16 {
					refuse(ReasonMSR, "rule %q step %d has MSR opcode %d", r.name, j, *sj.Opcode)
				} else {
					refuse(ReasonUnknownStep, "rule %q step %d has unknown opcode %d", r.name, j, *sj.Opcode)
				}
				continue
			}
			op = o
			arg = sj.Arg1
		default:
			return nil, crushErr(sp, "step has neither op nor opcode")
		}
		s := step{op: op}
		switch op {
		case opNoop, opEmit:
		default:
			if arg == nil {
				return nil, crushErr(sp, "step argument missing")
			}
			if *arg < math.MinInt32 || *arg > math.MaxInt32 {
				return nil, crushErr(sp, "step argument %d out of range", *arg)
			}
			s.arg = int32(*arg)
		}
		switch op {
		case opChooseFirstN, opChooseIndep, opChooseLeafFirstN, opChooseLeafIndep:
			if sj.Type == nil {
				return nil, crushErr(sp, "choose step without type")
			}
			t, ok := m.typeByName[*sj.Type]
			if !ok {
				refuse(ReasonInvalidMap, "rule %q step %d names unknown type %q", r.name, j, *sj.Type)
				continue
			}
			s.typ = t
		case opSetLocalFallback:
			if s.arg > 0 {
				refuse(ReasonLocalFallback, "rule %q sets choose_local_fallback_tries %d", r.name, s.arg)
			}
		case opSetChooseTries, opSetChooseLeafTries:
			if s.arg > maxTries {
				refuse(ReasonTunableRange, "rule %q sets %d tries, limit %d", r.name, s.arg, maxTries)
			}
		case opSetVaryR:
			if s.arg > 32 {
				refuse(ReasonTunableRange, "rule %q sets chooseleaf_vary_r %d", r.name, s.arg)
			}
		case opSetStable:
			if s.arg > 1 {
				refuse(ReasonTunableRange, "rule %q sets chooseleaf_stable %d", r.name, s.arg)
			}
		}
		r.steps = append(r.steps, s)
	}
	return r, nil
}

// validateRules sets rule.err for every rule that the engine refuses. It
// walks the buckets reachable from each take step.
func (m *CrushMap) validateRules() {
	subtree := m.subtreeErrors()
	for _, r := range m.rules {
		r.err = r.decodeErr
		if r.err == nil {
			r.err = m.ruleError(r, subtree)
		}
	}
}

func (m *CrushMap) ruleError(r *rule, subtree []error) error {
	refuse := func(reason Reason, format string, args ...any) error {
		e := unsupported(reason, format, args...)
		e.Rule = r.id
		return e
	}
	if m.tun.localFallback > 0 {
		return refuse(ReasonLocalFallback, "tunable choose_local_fallback_tries is %d", m.tun.localFallback)
	}
	if m.tun.varyR > 32 {
		return refuse(ReasonTunableRange, "tunable chooseleaf_vary_r is %d", m.tun.varyR)
	}
	if m.tun.totalTries+1 > maxTries {
		return refuse(ReasonTunableRange, "tunable choose_total_tries is %d, limit %d", m.tun.totalTries, maxTries-1)
	}
	if m.tun.stable > 1 {
		return refuse(ReasonTunableRange, "tunable chooseleaf_stable is %d", m.tun.stable)
	}
	for _, s := range r.steps {
		if s.op != opTake {
			continue
		}
		if s.arg >= 0 {
			if s.arg >= m.maxDevices {
				return refuse(ReasonInvalidMap, "rule %q takes device %d, max_devices is %d", r.name, s.arg, m.maxDevices)
			}
			continue
		}
		if m.bucket(s.arg) == nil {
			return refuse(ReasonInvalidMap, "rule %q takes missing bucket %d", r.name, s.arg)
		}
		if err := subtree[-1-int(s.arg)]; err != nil {
			var ue *UnsupportedError
			if ok := asUnsupported(err, &ue); ok {
				c := *ue
				c.Rule = r.id
				c.Detail = fmt.Sprintf("rule %q: %s", r.name, ue.Detail)
				return &c
			}
			return err
		}
	}
	return nil
}

func asUnsupported(err error, ue **UnsupportedError) bool {
	e, ok := err.(*UnsupportedError)
	if ok {
		*ue = e
	}
	return ok
}

// subtreeErrors returns, per bucket index, the first reason the subtree
// rooted at that bucket cannot be evaluated (nil if it can). It detects
// cycles. The walk is iterative so that deep hostile maps do not exhaust the
// stack.
func (m *CrushMap) subtreeErrors() []error {
	const (
		white = iota
		grey
		black
	)
	state := make([]uint8, len(m.buckets))
	errs := make([]error, len(m.buckets))
	type frame struct {
		idx  int
		next int
	}
	for root := range m.buckets {
		if m.buckets[root] == nil || state[root] != white {
			continue
		}
		stack := []frame{{idx: root}}
		state[root] = grey
		for len(stack) > 0 {
			f := &stack[len(stack)-1]
			b := m.buckets[f.idx]
			if f.next == 0 && errs[f.idx] == nil {
				errs[f.idx] = bucketOwnError(b)
			}
			if f.next >= len(b.items) {
				state[f.idx] = black
				stack = stack[:len(stack)-1]
				if len(stack) > 0 {
					p := stack[len(stack)-1].idx
					if errs[p] == nil {
						errs[p] = errs[f.idx]
					}
				}
				continue
			}
			item := b.items[f.next]
			f.next++
			if item >= 0 {
				if item >= m.maxDevices && errs[f.idx] == nil {
					e := unsupported(ReasonInvalidMap, "bucket %q (%d) holds device %d, max_devices is %d", b.name, b.id, item, m.maxDevices)
					e.Bucket = int64(b.id)
					errs[f.idx] = e
				}
				continue
			}
			ci := -1 - int(item)
			if ci >= len(m.buckets) || m.buckets[ci] == nil {
				if errs[f.idx] == nil {
					e := unsupported(ReasonInvalidMap, "bucket %q (%d) holds missing bucket %d", b.name, b.id, item)
					e.Bucket = int64(b.id)
					errs[f.idx] = e
				}
				continue
			}
			switch state[ci] {
			case white:
				state[ci] = grey
				stack = append(stack, frame{idx: ci})
			case grey:
				if errs[f.idx] == nil {
					e := unsupported(ReasonInvalidMap, "bucket %q (%d) is part of a cycle through bucket %d", b.name, b.id, item)
					e.Bucket = int64(b.id)
					errs[f.idx] = e
				}
			case black:
				if errs[f.idx] == nil {
					errs[f.idx] = errs[ci]
				}
			}
		}
	}
	return errs
}

func bucketOwnError(b *bucket) error {
	var e *UnsupportedError
	switch {
	case b.alg != "straw2":
		e = unsupported(ReasonLegacyBucketAlg, "bucket %q (%d) uses algorithm %q", b.name, b.id, b.alg)
	case b.hash != "rjenkins1":
		e = unsupported(ReasonBucketHash, "bucket %q (%d) uses hash %q", b.name, b.id, b.hash)
	case b.typ == 0:
		e = unsupported(ReasonInvalidMap, "bucket %q (%d) has the device type 0", b.name, b.id)
	default:
		return nil
	}
	e.Bucket = int64(b.id)
	return e
}

func (m *CrushMap) bucket(id int32) *bucket {
	if id >= 0 {
		return nil
	}
	idx := -1 - int64(id)
	if idx >= int64(len(m.buckets)) {
		return nil
	}
	return m.buckets[idx]
}

// chooseArgsFor returns the active set for key, falling back to -1.
func (m *CrushMap) chooseArgsFor(key int64) *chooseArgSet {
	if s, ok := m.chooseArgs[key]; ok {
		return s
	}
	return m.chooseArgs[-1]
}

// MaxDevices returns the number of device slots (highest device id + 1).
func (m *CrushMap) MaxDevices() int32 { return m.maxDevices }

// RuleIDs returns the rule ids in ascending order.
func (m *CrushMap) RuleIDs() []int64 {
	ids := make([]int64, 0, len(m.rules))
	for id := range m.rules {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// RuleError returns the refusal of a rule, nil if it can be evaluated, or
// ErrNotFound.
func (m *CrushMap) RuleError(id int64) error {
	r, ok := m.rules[id]
	if !ok {
		return fmt.Errorf("%w: rule %d", ErrNotFound, id)
	}
	return r.err
}

// TypeID resolves a bucket type name such as "host".
func (m *CrushMap) TypeID(name string) (int32, bool) {
	t, ok := m.typeByName[name]
	return t, ok
}

// BucketID resolves a bucket name.
func (m *CrushMap) BucketID(name string) (int32, bool) {
	for _, b := range m.buckets {
		if b != nil && b.name == name {
			return b.id, true
		}
	}
	return 0, false
}

func isShadow(b *bucket) bool { return strings.Contains(b.name, "~") }

// clone returns a copy that shares immutable buckets and rules; callers
// replace buckets they change and call validateRules afterwards.
func (m *CrushMap) clone() *CrushMap {
	c := *m
	c.buckets = append([]*bucket(nil), m.buckets...)
	c.rules = make(map[int64]*rule, len(m.rules))
	for id, r := range m.rules {
		rc := *r
		c.rules[id] = &rc
	}
	return &c
}
