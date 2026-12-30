package analysis

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// Accepted risks.
//
// A person can accept a risk of the design: a failure domain chosen on purpose (a rule that spreads copies over OSDs,
// not hosts), a pool of one copy, min_size 1, a cluster of one host, leftover exceptions of the OSD map. An acceptance
// records what the risk was on that day, so that a risk that becomes worse comes back. It hides the next action of the
// risk and clears the check that judges it, and changes nothing else: no fault of now, no analysis, nothing in the
// cluster.
//
// The code that tells the faults never reads an acceptance: NextActions, ProblemsOf, the survival, the simulator and the
// pulls take none (TestFaultsNeverReadAcceptances). Acceptances are applied afterwards, by the functions of this file,
// to the risks that DesignRisks names: to the next actions of designActions and to the facts of designFacts alone.

// The scopes of an acceptance.
const (
	ScopeRisk = "risk" // one risk, as it is today
	ScopeRule = "rule" // the loss of a whole host, for every pool of one rule
	ScopeAll  = "all"  // the loss of a whole host, for every rule of the failure domain
)

// The kinds of risk of the design.
const (
	RiskHostLoss       = "host-loss"
	RiskHostRecovery   = "host-recovery"
	RiskOneCopy        = "one-copy"
	RiskMinSizeOne     = "min-size-one"
	RiskOneHost        = "one-host"
	RiskUpmapLeftovers = "upmap-leftovers"
)

// designActions are the next actions that a person can accept, by the part of their id before ":", with the kind of
// their risk. No other action is ever hidden by an acceptance.
var designActions = map[string]string{
	"HOST_SINGLE_POINT":  RiskHostLoss,
	"HOST_LOSS_RECOVERY": RiskHostRecovery,
	"POOL_SIZE_ONE":      RiskOneCopy,
	"POOL_MIN_SIZE_ONE":  RiskMinSizeOne,
	"ONE_HOST":           RiskOneHost,
	"UPMAP_LEFTOVER":     RiskUpmapLeftovers,
}

// designFacts are the facts that an acceptance can mark accepted, by the kind of object. No other fact is ever changed
// by an acceptance.
var designFacts = map[string][]string{
	"cluster": {"oneHost", "upmapLeftover"},
	"host":    {"singlePoint"},
	"pool":    {"poolRedundancy"},
}

// IsDesignRisk says that the next action with this id is a risk of the design that a person can accept.
func IsDesignRisk(id string) bool {
	code, _, _ := strings.Cut(id, ":")
	_, ok := designActions[code]
	return ok
}

// Losses of a pool when the disks of a host are lost, from the least to the most. "recovery" is a pool that cannot
// get all its copies back without the host.
var lossRank = map[string]int{"": 0, string(Survives): 0, string(Uncertain): 0, "recovery": 1, string(IOStops): 2,
	string(MayLoseData): 3, string(DataLost): 4}

// effectRank orders what a leftover exception of the OSD map does, from the least to the most.
var effectRank = map[string]int{"none": 0, "assumed": 1, "unknown": 2, "present": 3}

// Risk is one risk of the design as the plugin sees it now, with the id of its next action.
type Risk struct {
	ID     string
	Kind   string
	Rule   string // host-loss: the name of the rule (its id when it has none)
	Domain string // host-loss: the failure domain that the rule writes
	Steps  []string
	Host   string // host-loss, host-recovery, one-host
	Pools  []RiskPool
	// Entries are the leftover exceptions of the OSD map (upmap-leftovers).
	Entries []AcceptedEntry
}

// RiskPool is one pool of a risk.
type RiskPool struct {
	Name string
	// Loss is what the pool loses: for host-loss when the disks of the host are lost, "recovery" for host-recovery.
	Loss      string
	PGs, Lose int
	// Data: the pool holds data, or its usage is not known.
	Data bool
	// The rule of the pool, for host-recovery.
	Rule, Domain string
	Steps        []string
}

// Acceptance is a risk of the design that a person accepted, with what it was on the day: the hosts and the pools it
// covered, and for the loss of a host what each pool lost. It is what the file of a cluster's accepted risks holds.
type Acceptance struct {
	Scope string `yaml:"scope" json:"scope"`
	Kind  string `yaml:"kind" json:"kind"`
	// Risk is the id of the next action, for the scope risk.
	Risk   string `yaml:"risk,omitempty" json:"risk,omitempty"`
	Rule   string `yaml:"rule,omitempty" json:"rule,omitempty"`
	Domain string `yaml:"failure_domain,omitempty" json:"failure_domain,omitempty"`
	// Steps are the steps of the rule on the day: a rule that changed is no longer what was accepted.
	Steps   []string        `yaml:"rule_steps,omitempty" json:"rule_steps,omitempty"`
	Hosts   []string        `yaml:"hosts,omitempty" json:"hosts,omitempty"`
	Pools   []AcceptedPool  `yaml:"pools,omitempty" json:"pools,omitempty"`
	Entries []AcceptedEntry `yaml:"entries,omitempty" json:"entries,omitempty"`
	Note    string          `yaml:"note,omitempty" json:"note,omitempty"`
	At      time.Time       `yaml:"accepted_at" json:"accepted_at"`
}

// AcceptedPool is a pool that an acceptance covers, with what it lost on the day.
type AcceptedPool struct {
	Name string `yaml:"name" json:"name"`
	Loss string `yaml:"loss,omitempty" json:"loss,omitempty"`
}

// AcceptedEntry is a leftover exception of the OSD map, with what it did on the day.
type AcceptedEntry struct {
	Entry  string `yaml:"entry" json:"entry"`
	Effect string `yaml:"effect" json:"effect"`
}

// MaxNoteBytes bounds the note of an acceptance.
const MaxNoteBytes = 500

// Key names an acceptance: a new one with the same key replaces it.
func (a Acceptance) Key() string {
	switch a.Scope {
	case ScopeRule:
		return "rule:" + a.Rule + ":" + a.Domain
	case ScopeAll:
		return "all:" + a.Domain
	}
	return "risk:" + a.Risk
}

// Validate says what is wrong with an acceptance that a file holds.
func (a Acceptance) Validate() error {
	kinds := slices.Collect(maps.Values(designActions))
	switch {
	case !slices.Contains(kinds, a.Kind):
		return fmt.Errorf("unknown kind %q", a.Kind)
	case a.At.IsZero():
		return errors.New("accepted_at is missing")
	case len(a.Note) > MaxNoteBytes:
		return fmt.Errorf("the note is longer than %d bytes", MaxNoteBytes)
	}
	switch a.Scope {
	case ScopeRisk:
		code, _, _ := strings.Cut(a.Risk, ":")
		if designActions[code] != a.Kind {
			return fmt.Errorf("risk %q is not of kind %s", a.Risk, a.Kind)
		}
	case ScopeRule, ScopeAll:
		if a.Kind != RiskHostLoss || a.Domain == "" || (a.Scope == ScopeRule) != (a.Rule != "") {
			return fmt.Errorf("a %s acceptance is of kind host-loss, with failure_domain and, for a rule, its name", a.Scope)
		}
	default:
		return fmt.Errorf("unknown scope %q", a.Scope)
	}
	return nil
}

// hasData says that the pool holds data, or that its usage is not known.
func hasData(p cluster.Pool) bool {
	if p.Stored == nil && p.Objects == nil {
		return true
	}
	return (p.Stored != nil && *p.Stored > 0) || (p.Objects != nil && *p.Objects > 0)
}

// ruleLabel is the name of a pool's rule as the next actions write it.
func ruleLabel(name string, id int64) string {
	if name == "" {
		return strconv.FormatInt(id, 10)
	}
	return name
}

// hostLoss is what the pool loses when the disks of its worst host are lost.
func hostLossOf(ps PoolSurvival) (Protection, bool) {
	for _, pr := range ps.Protections {
		if pr.Kind == "crush" && pr.Name == "host" {
			return pr, true
		}
	}
	return Protection{}, false
}

// singleCopy and minSizeOne are the settings of a pool that the checks judge.
func singleCopy(p cluster.Pool) bool {
	return (p.Type != "erasure" && p.Size == 1) || (p.Type == "erasure" && p.M != nil && *p.M == 0)
}

func minSizeOne(p cluster.Pool) bool { return p.Type != "erasure" && p.Size >= 2 && p.MinSize == 1 }

// leftoverEffect is what a leftover exception does, as a word of effectRank.
func leftoverEffect(l placement.LeftoverUpmap) string {
	switch {
	case l.Effect == placement.EffectPresent:
		return "present"
	case l.Effect == placement.EffectUnknown:
		return "unknown"
	case l.AssumedReweight:
		return "assumed"
	}
	return "none"
}

// DesignRisks are the risks of the design of snap that a person can accept, each with the id of its next action, as
// NextActions names them. surv, leftovers and capacity may be nil: their risks are then not named.
func DesignRisks(snap *cluster.Snapshot, surv *SurvivalReport, leftovers []placement.LeftoverUpmap, capacity *CapacityReport) []Risk {
	var out []Risk
	pools := map[string]cluster.Pool{}
	for _, p := range snap.Pools {
		pools[p.Name] = p
	}
	steps := map[int64][]string{}
	for _, r := range snap.CrushRules {
		steps[r.ID] = r.Steps
	}
	recovery := map[string]*PoolCapacity{}
	if _, one := onlyHost(snap); capacity != nil && !one {
		for i := range capacity.Pools {
			c := &capacity.Pools[i]
			if c.LostHost != "" && (c.CannotRecover > 0 || len(c.RecoveryBlocked) > 0) {
				recovery[c.Name] = c
			}
		}
	}
	merged := map[string]bool{}
	if _, one := onlyHost(snap); surv != nil && !one {
		byID := map[string]int{}
		for _, ps := range surv.Pools {
			pr, ok := hostLossOf(ps)
			if !ok || pr.Verdict != DataLost || ps.Size < 2 {
				continue
			}
			pool := pools[ps.Name]
			rule := ruleLabel(ps.Rule, pool.CrushRule)
			id := "HOST_SINGLE_POINT:" + rule + ":" + pr.WorstGroup
			i, ok := byID[id]
			if !ok {
				i = len(out)
				byID[id] = i
				out = append(out, Risk{ID: id, Kind: RiskHostLoss, Rule: rule, Domain: ps.RuleDomain, Steps: steps[pool.CrushRule], Host: pr.WorstGroup})
			}
			out[i].Pools = append(out[i].Pools, RiskPool{Name: ps.Name, Loss: string(pr.Verdict), PGs: pr.PGs, Lose: pr.PGsLoseData, Data: hasData(pool)})
			if r := recovery[ps.Name]; r != nil && r.LostHost == pr.WorstGroup {
				merged[ps.Name] = true
			}
		}
	}
	byHost := map[string][]RiskPool{}
	for name, r := range recovery {
		if merged[name] {
			continue
		}
		pool := pools[name]
		domain := ""
		if surv != nil {
			for _, ps := range surv.Pools {
				if ps.Name == name {
					domain = ps.RuleDomain
				}
			}
		}
		byHost[r.LostHost] = append(byHost[r.LostHost], RiskPool{Name: name, Loss: "recovery", Data: hasData(pool),
			Rule: ruleLabel(pool.RuleName, pool.CrushRule), Domain: domain, Steps: steps[pool.CrushRule]})
	}
	for _, h := range slices.Sorted(maps.Keys(byHost)) {
		out = append(out, Risk{ID: "HOST_LOSS_RECOVERY:" + h, Kind: RiskHostRecovery, Host: h, Pools: byHost[h]})
	}
	// Ceph's own POOL_NO_REDUNDANCY, raised and not muted, is a health check of Ceph: never a risk to accept here.
	warned := false
	if snap.Health != nil {
		for _, c := range snap.Health.Checks {
			warned = warned || (c.Code == "POOL_NO_REDUNDANCY" && !c.Muted)
		}
	}
	one, minOne := Risk{ID: "POOL_SIZE_ONE", Kind: RiskOneCopy}, Risk{ID: "POOL_MIN_SIZE_ONE", Kind: RiskMinSizeOne}
	for _, p := range snap.Pools {
		switch {
		case singleCopy(p) && !warned:
			one.Pools = append(one.Pools, RiskPool{Name: p.Name, Data: hasData(p)})
		case minSizeOne(p):
			minOne.Pools = append(minOne.Pools, RiskPool{Name: p.Name, Data: hasData(p)})
		}
	}
	if len(one.Pools) > 0 {
		out = append(out, one)
	}
	if len(minOne.Pools) > 0 {
		out = append(out, minOne)
	}
	if host, ok := onlyHost(snap); ok {
		r := Risk{ID: "ONE_HOST", Kind: RiskOneHost, Host: host}
		for _, p := range snap.Pools {
			r.Pools = append(r.Pools, RiskPool{Name: p.Name, Loss: string(DataLost), Data: hasData(p)})
		}
		out = append(out, r)
	}
	if len(leftovers) > 0 {
		r := Risk{ID: "UPMAP_LEFTOVER", Kind: RiskUpmapLeftovers}
		for _, l := range leftovers {
			r.Entries = append(r.Entries, AcceptedEntry{Entry: l.Table + " " + l.PG.String(), Effect: leftoverEffect(l)})
		}
		out = append(out, r)
	}
	for i := range out {
		slices.SortFunc(out[i].Pools, func(a, b RiskPool) int { return strings.Compare(a.Name, b.Name) })
	}
	return out
}

// osdHosts are the hosts that hold OSDs, sorted.
func osdHosts(snap *cluster.Snapshot) []string {
	var out []string
	for _, h := range snap.Hosts {
		if len(h.OSDs) > 0 {
			out = append(out, h.Name)
		}
	}
	slices.Sort(out)
	return out
}

// onlyHost is the host that holds every OSD, when one host holds them all.
func onlyHost(snap *cluster.Snapshot) (string, bool) {
	host, n := "", 0
	for _, h := range snap.Hosts {
		if len(h.OSDs) > 0 {
			host, n = h.Name, n+1
		}
	}
	return host, n == 1
}

// domainRank is the CRUSH type id of a failure domain: a lower one keeps copies in smaller parts. A domain that the
// map does not name, or none, is below every type.
func domainRank(snap *cluster.Snapshot, domain string) int {
	for _, t := range snap.CrushTypes {
		if t.Name == domain {
			return int(t.ID)
		}
	}
	return -1
}

// offersDomain says that the failure domain of a host-loss risk is below the host: the loss of a host is a choice of the
// design then. A rule over hosts that depends on one host does so because OSDs are down or hosts are too few, which is
// no failure domain to accept.
func offersDomain(snap *cluster.Snapshot, r Risk) bool {
	return r.Kind == RiskHostLoss && r.Domain != "" && domainRank(snap, r.Domain) >= 0 && domainRank(snap, r.Domain) < domainRank(snap, "host")
}

// acceptable says that the risk is a choice of the design at all, whatever a file holds.
func acceptable(snap *cluster.Snapshot, r Risk) bool {
	return r.Kind != RiskHostLoss || offersDomain(snap, r)
}

// ErrNoRisk: the risk is not in the newest analysis of the cluster.
var ErrNoRisk = errors.New("this risk is not in the newest analysis of the cluster")

// NewAcceptance builds the acceptance of a risk with the numbers of today: the hosts and pools it covers, and for the
// loss of a host what each pool loses.
func NewAcceptance(snap *cluster.Snapshot, surv *SurvivalReport, risks []Risk, id, scope, note string, now time.Time) (Acceptance, error) {
	i := slices.IndexFunc(risks, func(r Risk) bool { return r.ID == id })
	if i < 0 || !IsDesignRisk(id) {
		return Acceptance{}, ErrNoRisk
	}
	r := risks[i]
	if !acceptable(snap, r) {
		return Acceptance{}, errors.New("this rule spreads copies over hosts: that a pool depends on one host now is a fault, not a choice of the design")
	}
	note = strings.TrimSpace(note)
	if len(note) > MaxNoteBytes {
		return Acceptance{}, fmt.Errorf("the note is longer than %d bytes", MaxNoteBytes)
	}
	if strings.ContainsFunc(note, func(c rune) bool { return unicode.IsControl(c) && c != '\n' || unicode.Is(unicode.Cf, c) }) {
		return Acceptance{}, errors.New("the note holds a control character")
	}
	a := Acceptance{Scope: scope, Kind: r.Kind, Note: note, At: now.UTC().Truncate(time.Second)}
	switch scope {
	case ScopeRisk:
		a.Risk, a.Rule, a.Domain, a.Steps = r.ID, r.Rule, r.Domain, r.Steps
		if r.Host != "" {
			a.Hosts = []string{r.Host}
		}
		for _, p := range r.Pools {
			a.Pools = append(a.Pools, AcceptedPool{Name: p.Name, Loss: p.Loss})
		}
		a.Entries = r.Entries
	case ScopeRule, ScopeAll:
		if !offersDomain(snap, r) {
			return Acceptance{}, errors.New("only the loss of a host under a rule whose failure domain is below the host can be accepted for a rule or for all rules")
		}
		a.Domain = r.Domain
		if scope == ScopeRule {
			a.Rule, a.Steps = r.Rule, r.Steps
		}
		a.Hosts = osdHosts(snap)
		a.Pools = domainPools(snap, surv, a)
	default:
		return Acceptance{}, fmt.Errorf("unknown scope %q", scope)
	}
	return a, a.Validate()
}

// domainPools are the pools that a rule-wide or cluster-wide acceptance covers now, with what each loses when the disks
// of its worst host are lost.
func domainPools(snap *cluster.Snapshot, surv *SurvivalReport, a Acceptance) []AcceptedPool {
	var out []AcceptedPool
	if surv == nil {
		return out
	}
	for _, ps := range surv.Pools {
		if !domainCovers(a, ruleLabel(ps.Rule, poolByName(snap, ps.Name).CrushRule), ps.RuleDomain, nil, false) {
			continue
		}
		loss := ""
		if pr, ok := hostLossOf(ps); ok {
			loss = string(pr.Verdict)
		}
		out = append(out, AcceptedPool{Name: ps.Name, Loss: loss})
	}
	slices.SortFunc(out, func(x, y AcceptedPool) int { return strings.Compare(x.Name, y.Name) })
	return out
}

func poolByName(snap *cluster.Snapshot, name string) cluster.Pool {
	for _, p := range snap.Pools {
		if p.Name == name {
			return p
		}
	}
	return cluster.Pool{}
}

// domainCovers says that a rule-wide or cluster-wide acceptance is about this rule, with steps compared when withSteps.
func domainCovers(a Acceptance, rule, domain string, steps []string, withSteps bool) bool {
	switch a.Scope {
	case ScopeRule:
		return a.Rule == rule && a.Domain == domain && (!withSteps || slices.Equal(a.Steps, steps))
	case ScopeAll:
		return a.Domain == domain
	}
	return false
}

// Returned says that a person accepted a risk and why it is shown again.
type Returned struct {
	Key    string    `json:"key"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

// Judged is what the acceptances of a cluster do to its risks of now.
type Judged struct {
	// Covered: the acceptance that hides each risk, by risk id.
	Covered map[string]Acceptance
	// Back: risks that an acceptance covered and no longer does, with why.
	Back map[string]Returned
	// New: the pools that each rule-wide or cluster-wide acceptance covers and did not on its day, by key.
	New map[string][]string
	// Hides: the risks that each acceptance hides now, by key.
	Hides map[string][]string
}

func poolLosses(ps []AcceptedPool) map[string]string {
	m := make(map[string]string, len(ps))
	for _, p := range ps {
		m[p.Name] = p.Loss
	}
	return m
}

func lossWords(loss string) string {
	switch loss {
	case string(DataLost):
		return "loses data"
	case string(MayLoseData):
		return "may lose data"
	case string(IOStops):
		return "stops I/O"
	case "recovery":
		return "cannot fully recover"
	}
	return "keeps its data"
}

// judgeOne says whether the acceptance is about the risk, and if so whether it still covers it: back is why not. new are
// the pools of the risk that a rule-wide or cluster-wide acceptance covers and did not on its day.
func judgeOne(snap *cluster.Snapshot, a Acceptance, r Risk) (about bool, back string, added []string) {
	recorded := poolLosses(a.Pools)
	worse := func(p RiskPool) string {
		if was, ok := recorded[p.Name]; ok && lossRank[p.Loss] > lossRank[was] {
			return fmt.Sprintf("pool %s now %s when the disks of host %s are lost (when you accepted: %s)", p.Name, lossWords(p.Loss), r.Host, lossWords(was))
		}
		return ""
	}
	if a.Scope == ScopeRisk {
		if a.Risk != r.ID || a.Kind != r.Kind {
			return false, "", nil
		}
		if r.Kind == RiskHostLoss {
			switch {
			case r.Domain != a.Domain:
				return true, fmt.Sprintf("rule %s spreads copies over %s now, not over %s", r.Rule, domainWords(r.Domain), domainWords(a.Domain)), nil
			case !slices.Equal(r.Steps, a.Steps):
				return true, "rule " + r.Rule + " changed", nil
			}
		}
		if r.Kind == RiskOneHost && !slices.Contains(a.Hosts, r.Host) {
			return true, "every OSD is on host " + r.Host + " now", nil
		}
		for _, p := range r.Pools {
			if _, ok := recorded[p.Name]; !ok && p.Data {
				return true, "pool " + p.Name + " is new since you accepted", nil
			}
			if why := worse(p); why != "" {
				return true, why, nil
			}
		}
		was := map[string]string{}
		for _, e := range a.Entries {
			was[e.Entry] = e.Effect
		}
		for _, e := range r.Entries {
			before, ok := was[e.Entry]
			switch {
			case !ok:
				return true, e.Entry + " is new since you accepted", nil
			case effectRank[e.Effect] > effectRank[before]:
				return true, e.Entry + " now changes where its placement group is, or its effect is not known", nil
			}
		}
		return true, "", nil
	}
	if a.Kind != RiskHostLoss || r.Kind != RiskHostLoss || (a.Scope == ScopeRule && a.Rule != r.Rule) {
		return false, "", nil
	}
	if r.Domain != a.Domain {
		if a.Scope == ScopeAll && domainRank(snap, r.Domain) > domainRank(snap, a.Domain) {
			return false, "", nil // a stronger domain that depends on one host: not what was accepted, nor worse than it
		}
		return true, fmt.Sprintf("rule %s spreads copies over %s now, not over %s", r.Rule, domainWords(r.Domain), domainWords(a.Domain)), nil
	}
	if a.Scope == ScopeRule && !slices.Equal(r.Steps, a.Steps) {
		return true, "rule " + r.Rule + " changed", nil
	}
	// A host that came is a host whose loss nobody accepted, wherever the analysis finds the worst loss now.
	for _, h := range append([]string{r.Host}, osdHosts(snap)...) {
		if !slices.Contains(a.Hosts, h) {
			return true, "host " + h + " is new since you accepted", nil
		}
	}
	for _, p := range r.Pools {
		if why := worse(p); why != "" {
			return true, why, nil
		}
		if _, ok := recorded[p.Name]; !ok {
			added = append(added, p.Name)
		}
	}
	return true, "", added
}

// JudgeAccepted applies the acceptances of a cluster to its risks of now. An acceptance that still covers a risk hides it; one
// that no longer does says why the risk is back. A rule-wide or cluster-wide acceptance also covers what cannot recover
// without a host, for the pools of its rules and its hosts.
func JudgeAccepted(snap *cluster.Snapshot, risks []Risk, accepted []Acceptance) Judged {
	j := Judged{Covered: map[string]Acceptance{}, Back: map[string]Returned{}, New: map[string][]string{}, Hides: map[string][]string{}}
	cover := func(r Risk, a Acceptance) {
		j.Covered[r.ID] = a
		j.Hides[a.Key()] = append(j.Hides[a.Key()], r.ID)
	}
	// The narrowest acceptance first: a risk that one accepted alone is that one's.
	order := slices.Clone(accepted)
	rank := map[string]int{ScopeRisk: 0, ScopeRule: 1, ScopeAll: 2}
	slices.SortStableFunc(order, func(x, y Acceptance) int { return cmp.Compare(rank[x.Scope], rank[y.Scope]) })
	for _, r := range risks {
		var covering *Acceptance
		var back *Returned
		var added []string
		for _, a := range order {
			about, why, newPools := judgeOne(snap, a, r)
			switch {
			case !about:
			case why == "" && covering == nil && acceptable(snap, r):
				covering, added = &a, newPools
			case why != "" && (back == nil || a.At.After(back.At)):
				back = &Returned{Key: a.Key(), At: a.At, Reason: why}
			}
		}
		if covering == nil && r.Kind == RiskHostRecovery {
			covering = recoveryCover(r, accepted)
		}
		switch {
		case covering != nil:
			cover(r, *covering)
			if len(added) > 0 {
				key := covering.Key()
				j.New[key] = slices.Compact(slices.Sorted(slices.Values(append(j.New[key], added...))))
			}
		case back != nil:
			j.Back[r.ID] = *back
		}
	}
	return j
}

// recoveryCover is the rule-wide or cluster-wide acceptance that covers every pool of a host-recovery risk, and the host.
func recoveryCover(r Risk, accepted []Acceptance) *Acceptance {
	var first *Acceptance
	for _, p := range r.Pools {
		i := slices.IndexFunc(accepted, func(a Acceptance) bool {
			return a.Kind == RiskHostLoss && slices.Contains(a.Hosts, r.Host) && domainCovers(a, p.Rule, p.Domain, p.Steps, true)
		})
		if i < 0 {
			return nil
		}
		if first == nil {
			first = &accepted[i]
		}
	}
	return first
}

// OfferScope is one way to accept a risk: its scope and, in one sentence with the numbers of today, what is accepted
// and when it comes back.
type OfferScope struct {
	Scope    string `json:"scope"`
	Label    string `json:"label"`
	Sentence string `json:"sentence"`
}

// Offer is how a risk of the design can be accepted.
type Offer struct {
	Scopes []OfferScope `json:"scopes"`
}

// inWords lists names in words: "a", "a and b", "a, b and c", at most six and how many more.
func inWords(list []string) string {
	if len(list) > 6 {
		return strings.Join(list[:5], ", ") + " and " + strconv.Itoa(len(list)-5) + " more"
	}
	switch len(list) {
	case 0:
		return ""
	case 1:
		return list[0]
	}
	return strings.Join(list[:len(list)-1], ", ") + " and " + list[len(list)-1]
}

func poolWord(n int) string {
	if n == 1 {
		return "pool"
	}
	return "pools"
}

// byLoss says what the pools lose when the disks of one host are lost: "pools a and b lose data, pool c stops I/O".
func byLoss(ps []AcceptedPool) string {
	groups := map[string][]string{}
	for _, p := range ps {
		groups[p.Loss] = append(groups[p.Loss], p.Name)
	}
	var parts []string
	for _, loss := range []string{string(DataLost), string(MayLoseData), string(IOStops)} {
		if g := groups[loss]; len(g) > 0 {
			verb := lossWords(loss)
			if len(g) > 1 {
				verb = strings.Replace(verb, "s ", " ", 1)
			}
			parts = append(parts, poolWord(len(g))+" "+inWords(g)+" "+verb)
		}
	}
	if len(parts) == 0 {
		return "no pool loses data"
	}
	return strings.Join(parts, ", ")
}

// Offers are the ways to accept each risk of the design, by risk id, with the numbers of today.
func Offers(snap *cluster.Snapshot, surv *SurvivalReport, risks []Risk) map[string]*Offer {
	out := map[string]*Offer{}
	hosts := osdHosts(snap)
	for _, r := range risks {
		var poolNames []string
		for _, p := range r.Pools {
			poolNames = append(poolNames, p.Name)
		}
		capital := strings.ToUpper(poolWord(len(poolNames))[:1]) + poolWord(len(poolNames))[1:]
		single := map[bool]string{true: "s", false: ""}[len(poolNames) == 1]
		o := &Offer{}
		switch r.Kind {
		case RiskHostLoss:
			if !offersDomain(snap, r) {
				continue
			}
			var lost []string
			for _, p := range r.Pools {
				lost = append(lost, fmt.Sprintf("%s (%d of %d placement groups)", p.Name, p.Lose, p.PGs))
			}
			verb := "loses"
			if len(lost) > 1 {
				verb = "lose"
			}
			o.Scopes = append(o.Scopes, OfferScope{Scope: ScopeRisk, Label: "This risk", Sentence: fmt.Sprintf(
				"If the disks of host %s are lost, %s %s %s data. You accept that for this host and these pools; it comes back for another pool with data, a change of rule %s, or a loss that takes more.",
				r.Host, poolWord(len(lost)), inWords(lost), verb, r.Rule)})
			rule := Acceptance{Scope: ScopeRule, Kind: RiskHostLoss, Rule: r.Rule, Domain: r.Domain}
			o.Scopes = append(o.Scopes, OfferScope{Scope: ScopeRule, Label: "Rule " + r.Rule, Sentence: fmt.Sprintf(
				"Rule %s keeps copies on different %s, not on different hosts: if the disks of one host are lost, %s. You accept the loss of a whole host for every pool of this rule, also pools that are made later; it comes back for a host other than %s, a change of the rule, or a loss that takes more.",
				r.Rule, domainWords(r.Domain), byLoss(domainPools(snap, surv, rule)), inWords(hosts))})
			all := Acceptance{Scope: ScopeAll, Kind: RiskHostLoss, Domain: r.Domain}
			var rules []string
			for _, cr := range snap.CrushRules {
				if cr.FailureDomain == r.Domain {
					rules = append(rules, cr.Name)
				}
			}
			o.Scopes = append(o.Scopes, OfferScope{Scope: ScopeAll, Label: "All rules over " + domainWords(r.Domain), Sentence: fmt.Sprintf(
				"%s %s keep%s copies on different %s, not on different hosts: if the disks of one host are lost, %s. You accept the loss of a whole host for every rule with failure domain %s, also pools and rules that are made later; it comes back for a host other than %s, a rule with a weaker failure domain, or a loss that takes more.",
				map[bool]string{true: "Rule", false: "Rules"}[len(rules) == 1], inWords(rules), map[bool]string{true: "s", false: ""}[len(rules) == 1],
				domainWords(r.Domain), byLoss(domainPools(snap, surv, all)), r.Domain, inWords(hosts))})
		case RiskHostRecovery:
			o.Scopes = append(o.Scopes, OfferScope{Scope: ScopeRisk, Label: "This risk", Sentence: fmt.Sprintf(
				"Without the OSDs of host %s, %s %s cannot get all copies back. You accept that for this host and these pools; it comes back for another pool with data.",
				r.Host, poolWord(len(poolNames)), inWords(poolNames))})
		case RiskOneCopy:
			o.Scopes = append(o.Scopes, OfferScope{Scope: ScopeRisk, Label: "This risk", Sentence: fmt.Sprintf(
				"%s %s keep%s one copy: its data is lost when one of its disks fails. You accept that for these pools; it comes back for another pool of one copy that holds data.",
				capital, inWords(poolNames), single)})
		case RiskMinSizeOne:
			o.Scopes = append(o.Scopes, OfferScope{Scope: ScopeRisk, Label: "This risk", Sentence: fmt.Sprintf(
				"%s %s take%s writes with one copy left (min_size 1): a further failure loses them. You accept that for these pools; it comes back for another pool with min_size 1 that holds data.",
				capital, inWords(poolNames), single)})
		case RiskOneHost:
			o.Scopes = append(o.Scopes, OfferScope{Scope: ScopeRisk, Label: "This risk", Sentence: fmt.Sprintf(
				"Every OSD is on host %s: when its disks are lost, every pool is lost (%s). You accept that; it comes back for another pool that holds data, or when the OSDs are on another host.",
				r.Host, inWords(poolNames))})
		case RiskUpmapLeftovers:
			counts := map[string]int{}
			for _, e := range r.Entries {
				counts[e.Effect]++
			}
			o.Scopes = append(o.Scopes, OfferScope{Scope: ScopeRisk, Label: "This risk", Sentence: fmt.Sprintf(
				"%d exceptions of the OSD map name OSDs that do not exist (%d without effect, %d not computed, %d that change a placement). You accept them as they are; it comes back for another exception, or one that then changes a placement.",
				len(r.Entries), counts["none"]+counts["assumed"], counts["unknown"], counts["present"])})
		}
		out[r.ID] = o
	}
	return out
}

// WithAcceptances are the next actions with the risks that an acceptance covers taken out, those that came back marked,
// and each risk of the design offered for acceptance. Only the actions of designActions are touched; actions is not
// changed.
func WithAcceptances(actions []Action, j Judged, offers map[string]*Offer) []Action {
	out := make([]Action, 0, len(actions))
	for _, a := range actions {
		if IsDesignRisk(a.ID) {
			if _, hidden := j.Covered[a.ID]; hidden {
				continue
			}
			a.Accept = offers[a.ID]
			if back, ok := j.Back[a.ID]; ok {
				a.Back = &back
			}
		}
		out = append(out, a)
	}
	return out
}

// AcceptedView is an acceptance as a page and an agent read it.
type AcceptedView struct {
	Key   string    `json:"key"`
	Scope string    `json:"scope"`
	Kind  string    `json:"kind"`
	At    time.Time `json:"at"`
	Note  string    `json:"note,omitempty"`
	// Sentence says what was accepted, in words.
	Sentence string `json:"sentence"`
	// Hides are the titles of the next actions that it hides now; Back those that came back.
	Hides []string `json:"hides"`
	Back  []string `json:"back"`
	// NewPools are pools that it covers and did not on its day, until the person confirms them.
	NewPools []string `json:"new_pools"`
}

// Sentence says what an acceptance accepted, in words.
func (a Acceptance) Sentence() string {
	var ps []string
	for _, p := range a.Pools {
		ps = append(ps, p.Name)
	}
	switch {
	case a.Scope == ScopeRule:
		return fmt.Sprintf("The loss of a whole host for every pool of rule %s, which keeps copies on different %s (hosts %s).", a.Rule, domainWords(a.Domain), inWords(a.Hosts))
	case a.Scope == ScopeAll:
		return fmt.Sprintf("The loss of a whole host for every rule with failure domain %s (hosts %s).", a.Domain, inWords(a.Hosts))
	case a.Kind == RiskHostLoss:
		return fmt.Sprintf("The loss of the disks of host %s for %s %s (rule %s).", inWords(a.Hosts), poolWord(len(ps)), inWords(ps), a.Rule)
	case a.Kind == RiskHostRecovery:
		return fmt.Sprintf("Without the OSDs of host %s, %s %s cannot get all copies back.", inWords(a.Hosts), poolWord(len(ps)), inWords(ps))
	case a.Kind == RiskOneCopy:
		return fmt.Sprintf("One copy of %s %s.", poolWord(len(ps)), inWords(ps))
	case a.Kind == RiskMinSizeOne:
		return fmt.Sprintf("min_size 1 of %s %s.", poolWord(len(ps)), inWords(ps))
	case a.Kind == RiskOneHost:
		return fmt.Sprintf("Every OSD on host %s.", inWords(a.Hosts))
	}
	return fmt.Sprintf("%d leftover exceptions of the OSD map.", len(a.Entries))
}

// AcceptedViews are the acceptances of a cluster with what each hides now, what came back, and the pools that are new
// since. titles are the titles of the next actions, by id.
func AcceptedViews(accepted []Acceptance, j Judged, titles map[string]string) []AcceptedView {
	out := make([]AcceptedView, 0, len(accepted))
	for _, a := range accepted {
		key := a.Key()
		v := AcceptedView{Key: key, Scope: a.Scope, Kind: a.Kind, At: a.At, Note: a.Note, Sentence: a.Sentence(), Hides: []string{}, Back: []string{}, NewPools: []string{}}
		for _, id := range j.Hides[key] {
			v.Hides = append(v.Hides, cmp.Or(titles[id], id))
		}
		for _, id := range slices.Sorted(maps.Keys(j.Back)) {
			if j.Back[id].Key == key {
				v.Back = append(v.Back, cmp.Or(titles[id], id))
			}
		}
		v.NewPools = append(v.NewPools, j.New[key]...)
		out = append(out, v)
	}
	return out
}

// WithNewPools is the acceptance with the pools that are new since its day added, as they are now: the person saw them.
func WithNewPools(snap *cluster.Snapshot, surv *SurvivalReport, a Acceptance) Acceptance {
	if a.Scope == ScopeRisk {
		return a
	}
	now := domainPools(snap, surv, a)
	known := poolLosses(a.Pools)
	b := a
	b.Pools = slices.Clone(a.Pools)
	for _, p := range now {
		if _, ok := known[p.Name]; !ok {
			b.Pools = append(b.Pools, p)
		}
	}
	slices.SortFunc(b.Pools, func(x, y AcceptedPool) int { return strings.Compare(x.Name, y.Name) })
	return b
}

// AcceptedProblems are the facts p with those of the accepted risks marked accepted: state "accepted" and when. Only the
// facts of designFacts are touched, and only when they say a fault; p is not changed.
func AcceptedProblems(p *Problems, risks []Risk, j Judged) *Problems {
	if p == nil || len(j.Covered) == 0 {
		return p
	}
	out := &Problems{Cluster: maps.Clone(p.Cluster), Hosts: maps.Clone(p.Hosts), OSDs: p.OSDs, Pools: maps.Clone(p.Pools)}
	accepted := func(a Acceptance) Fact {
		return Fact{Map: map[string]string{"state": "accepted", "accepted": stamp(a.At), "scope": a.Scope}}
	}
	covered := func(id string) (Acceptance, bool) { a, ok := j.Covered[id]; return a, ok }
	isFault := func(f Facts, name string) bool { return f[name].Map["state"] != "" && f[name].Map["state"] != StateOK }

	if a, ok := covered("ONE_HOST"); ok && isFault(out.Cluster, "oneHost") {
		out.Cluster["oneHost"] = accepted(a)
	}
	if a, ok := covered("UPMAP_LEFTOVER"); ok && isFault(out.Cluster, "upmapLeftover") {
		out.Cluster["upmapLeftover"] = accepted(a)
	}
	// A host: the pools that lose data with its disks, less those of the risks that are accepted.
	for name, facts := range out.Hosts {
		if facts["singlePoint"].Map["state"] != stateFault {
			continue
		}
		var open []string
		var last Acceptance
		for _, r := range risks {
			if r.Kind != RiskHostLoss || r.Host != name {
				continue
			}
			if a, ok := covered(r.ID); ok {
				if a.At.After(last.At) {
					last = a
				}
				continue
			}
			for _, rp := range r.Pools {
				open = append(open, rp.Name)
			}
		}
		if last.At.IsZero() {
			continue
		}
		facts = maps.Clone(facts)
		if len(open) == 0 {
			facts["singlePoint"] = accepted(last)
		} else {
			slices.Sort(open)
			open = slices.Compact(open)
			facts["singlePoint"] = Fact{Map: map[string]string{"state": stateFault, "pools": cut(strings.Join(open, ", ")), "count": strconv.Itoa(len(open))}}
		}
		out.Hosts[name] = facts
	}
	byState := map[string]string{"one-copy": "POOL_SIZE_ONE", "min-size-one": "POOL_MIN_SIZE_ONE"}
	for id, facts := range out.Pools {
		red := facts["poolRedundancy"].Map
		risk, ok := byState[red["state"]]
		if !ok {
			continue
		}
		a, ok := covered(risk)
		if !ok {
			continue
		}
		m := maps.Clone(red)
		m["state"], m["accepted"], m["scope"] = "accepted", stamp(a.At), a.Scope
		facts = maps.Clone(facts)
		facts["poolRedundancy"] = Fact{Map: m}
		out.Pools[id] = facts
	}
	return out
}
