// f6: array-based port of readcost/f6/sim.py + sim_final.py (the F6 offline model), for graphs of 10^6-10^7 keys.
//
// Input: a graph in the generator's binary format (glib.write_bin), optionally gzipped, and changed-key
// sets (one file per scenario, written by glib.write_changed). Output: the lines sim_final.py prints, for the
// scenarios given, in the same format, so the two can be compared with diff.
//
// usage: f6 [-layouts] [-noop] [-scen 'NAME=changed.bin' ...] [-build 'changed.bin'] [-only 'today,stage 5'] graph.bin[.gz]
//   -noop            run the no-op scenario (empty changed set)
//   -scen NAME=FILE  run a scenario with the changed set in FILE
//   -build FILE      also run sim_final's four synthetic BUILD scenarios on top of the changed set in FILE
//   -layouts         print the three "layout" lines (needs the Q1 variant: one more p92 pass)
//   -only LIST       print only the configurations whose names start with one of these prefixes
package main

import (
	"bufio"
	"compress/gzip"
	"container/heap"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"time"
)

type Graph struct {
	n      int
	vocab  []string
	typ    []uint16
	ov, lk []bool
	rank   []int32
	size   []uint32
	ip     []int64
	ind    []int32
	pip    []int64
	pind   []int32
	topo   []int32
}

func readAll(path string) io.Reader {
	f, err := os.Open(path)
	if err != nil {
		panic(err)
	}
	var r io.Reader = bufio.NewReaderSize(f, 1<<20)
	if strings.HasSuffix(path, ".gz") {
		z, err := gzip.NewReader(r)
		if err != nil {
			panic(err)
		}
		r = bufio.NewReaderSize(z, 1<<20)
	}
	return r
}

func rd(r io.Reader, v interface{}) {
	if err := binary.Read(r, binary.LittleEndian, v); err != nil {
		panic(err)
	}
}

func load(path string) *Graph {
	r := readAll(path)
	magic := make([]byte, 4)
	rd(r, magic)
	if string(magic) != "F6G1" {
		panic("bad magic")
	}
	var n32, nv uint32
	var m64 uint64
	rd(r, &n32)
	rd(r, &m64)
	rd(r, &nv)
	g := &Graph{n: int(n32)}
	for i := 0; i < int(nv); i++ {
		var l uint16
		rd(r, &l)
		b := make([]byte, l)
		rd(r, b)
		g.vocab = append(g.vocab, string(b))
	}
	n := g.n
	g.typ = make([]uint16, n)
	rd(r, g.typ)
	fl := make([]uint8, n)
	rd(r, fl)
	g.ov = make([]bool, n)
	g.lk = make([]bool, n)
	for i, f := range fl {
		g.ov[i] = f&1 != 0
		g.lk[i] = f&2 != 0
	}
	g.rank = make([]int32, n)
	rd(r, g.rank)
	g.size = make([]uint32, n)
	rd(r, g.size)
	g.ip = make([]int64, n+1)
	rd(r, g.ip)
	g.ind = make([]int32, m64)
	rd(r, g.ind)
	// parents (ascending parent index, as sim_final's par lists)
	cnt := make([]int64, n+1)
	for _, d := range g.ind {
		cnt[d+1]++
	}
	for i := 0; i < n; i++ {
		cnt[i+1] += cnt[i]
	}
	g.pip = cnt
	g.pind = make([]int32, m64)
	pos := make([]int64, n)
	copy(pos, cnt[:n])
	for k := 0; k < n; k++ {
		for _, d := range g.ind[g.ip[k]:g.ip[k+1]] {
			g.pind[pos[d]] = int32(k)
			pos[d]++
		}
	}
	// topological order, dependencies first: sim.py's iterative DFS post-order (from every key in index order,
	// dependencies in stored order). Translated graphs contain a few two-key cycles; this order handles them
	// exactly as sim.py does.
	seen := make([]bool, n)
	q := make([]int32, 0, n)
	stk := make([]int32, 0, 1024)
	pos = make([]int64, 0, 1024)
	for r := 0; r < n; r++ {
		if seen[r] {
			continue
		}
		seen[r] = true
		stk = append(stk[:0], int32(r))
		pos = append(pos[:0], g.ip[r])
		for len(stk) > 0 {
			k := stk[len(stk)-1]
			i := pos[len(pos)-1]
			pushed := false
			for ; i < g.ip[k+1]; i++ {
				d := g.ind[i]
				if !seen[d] {
					seen[d] = true
					pos[len(pos)-1] = i + 1
					stk = append(stk, d)
					pos = append(pos, g.ip[d])
					pushed = true
					break
				}
			}
			if !pushed {
				q = append(q, k)
				stk = stk[:len(stk)-1]
				pos = pos[:len(pos)-1]
			}
		}
	}
	g.topo = q
	return g
}

func (g *Graph) deps(k int32) []int32 { return g.ind[g.ip[k]:g.ip[k+1]] }
func (g *Graph) pars(k int32) []int32 { return g.pind[g.pip[k]:g.pip[k+1]] }

func loadChanged(path string, n int) []bool {
	r := readAll(path)
	var c uint32
	rd(r, &c)
	v := make([]int32, c)
	rd(r, v)
	ch := make([]bool, n)
	for _, x := range v {
		ch[x] = true
	}
	return ch
}

// ---------------------------------------------------------------- p92 layout (sim.py p92)

// Layout holds H (the hoisted dependencies of each key) as one flat array: key k's list is
// Hflat[Hst[k] : Hst[k]+Hln[k]]. Flat storage keeps 10^7-key runs within a few GB.
type Layout struct {
	Hst   []int64
	Hln   []int32
	Hflat []int32
	Nlen  []int32
	Nsz   []uint64
}

func (L *Layout) get(k int32) []int32 { return L.Hflat[L.Hst[k] : L.Hst[k]+int64(L.Hln[k])] }

type rheap struct {
	r    []int32
	rank []int32
}

func (h *rheap) Len() int            { return len(h.r) }
func (h *rheap) Less(i, j int) bool  { return h.rank[h.r[i]] > h.rank[h.r[j]] }
func (h *rheap) Swap(i, j int)       { h.r[i], h.r[j] = h.r[j], h.r[i] }
func (h *rheap) Push(x interface{}) { h.r = append(h.r, x.(int32)) }
func (h *rheap) Pop() interface{} {
	o := h.r
	x := o[len(o)-1]
	h.r = o[:len(o)-1]
	return x
}

func p92(g *Graph, m int, maynest []bool) *Layout {
	n := g.n
	L := &Layout{Hst: make([]int64, n), Hln: make([]int32, n), Hflat: make([]int32, 0, 4*n)}
	H := L.get
	// S: kind 0 = same list as H, 1 = own list in Sflat, Snone = none
	Sst := make([]int64, n)
	Sln := make([]int32, n)
	Sown := make([]bool, n)
	Sflat := make([]int32, 0, n)
	S := func(k int32) []int32 {
		if Sown[k] {
			return Sflat[Sst[k] : Sst[k]+int64(Sln[k])]
		}
		return L.get(k)
	}
	Snone := make([]bool, n)
	Nlen := make([]int32, n)
	Nsz := make([]uint64, n)
	hst := make([]int32, n) // stamp: in hoisted
	nst := make([]int32, n) // stamp: in nested
	sst := make([]int32, n) // settled
	rst := make([]int32, n) // replaced
	for i := range hst {
		hst[i], nst[i], sst[i], rst[i] = -1, -1, -1, -1
	}
	hp := &rheap{rank: g.rank}
	var hlist, pend []int32
	for _, k := range g.topo {
		if g.ov[k] || g.ip[k+1] == g.ip[k] {
			continue
		}
		rk := g.rank[k]
		hlist = hlist[:0]
		hp.r = hp.r[:0]
		nh := 0
		var nested []int32
		hoist := func(d int32) {
			hst[d] = k
			nh++
			hlist = append(hlist, d)
			if !g.ov[d] && g.rank[d] > rk && !Snone[d] && maynest[d] {
				heap.Push(hp, d)
			}
		}
		for _, d := range g.deps(k) {
			if hst[d] != k {
				hoist(d)
			}
		}
		for hp.Len() > 0 {
			d := heap.Pop(hp).(int32)
			cur := nh
			nw := cur - 1
			for _, s := range S(d) {
				if s != k && hst[s] != k && nst[s] != k {
					nw++
				}
			}
			if nw <= m || nw <= cur {
				hst[d] = -2 // discarded
				nh--
				nst[d] = k
				nested = append(nested, d)
				pend = append(pend[:0], d)
				rdk := g.rank[d]
				for len(pend) > 0 {
					x := pend[len(pend)-1]
					pend = pend[:len(pend)-1]
					for _, h := range H(x) {
						if h != k && hst[h] != k && nst[h] != k {
							if g.rank[h] > rdk {
								nst[h] = k
								nested = append(nested, h)
								pend = append(pend, h)
							} else {
								hoist(h)
							}
						}
					}
				}
			}
		}
		L.Hst[k] = int64(len(L.Hflat))
		for _, d := range hlist {
			if hst[d] == k {
				L.Hflat = append(L.Hflat, d)
			}
		}
		L.Hln[k] = int32(int64(len(L.Hflat)) - L.Hst[k])
		hk := L.get(k)
		Nlen[k] = int32(len(nested))
		var sz uint64
		for _, d := range nested {
			sz += uint64(g.size[d])
		}
		Nsz[k] = sz
		// S
		pend = append(pend[:0], hk...)
		ok := true
		var settled []int32
		nrep := 0
		for len(pend) > 0 {
			d := pend[len(pend)-1]
			pend = pend[:len(pend)-1]
			if sst[d] == k || rst[d] == k {
				continue
			}
			if g.rank[d] < rk {
				sst[d] = k
				settled = append(settled, d)
			} else if g.rank[d] > rk {
				if g.ov[d] || Snone[d] || !maynest[d] || nrep >= m {
					ok = false
					break
				}
				rst[d] = k
				nrep++
				pend = append(pend, S(d)...)
			}
		}
		mm := m
		if mm < 1 {
			mm = 1
		}
		if !ok {
			Snone[k] = true
		} else if nrep == 0 {
			// S(k) = H(k)
		} else if len(settled) > mm {
			Snone[k] = true
		} else {
			Sown[k] = true
			Sst[k] = int64(len(Sflat))
			Sln[k] = int32(len(settled))
			Sflat = append(Sflat, settled...)
		}
	}
	L.Nlen, L.Nsz = Nlen, Nsz
	return L
}

// ---------------------------------------------------------------- simulate (sim_final.py)

type Model struct {
	g      *Graph
	SRC    []bool
	narrow []bool
	no     []bool
	tix    map[string]uint16
	flagsC map[string][]bool
}

func key(stop []string) string {
	s := append([]string(nil), stop...)
	sort.Strings(s)
	// dedupe
	o := s[:0]
	for i, x := range s {
		if i == 0 || x != s[i-1] {
			o = append(o, x)
		}
	}
	return strings.Join(o, ",")
}

func (M *Model) flags(stop []string) []bool {
	kk := key(stop)
	if f, ok := M.flagsC[kk]; ok {
		return f
	}
	g := M.g
	in := make([]bool, len(g.vocab))
	for _, t := range stop {
		if i, ok := M.tix[t]; ok {
			in[i] = true
		}
	}
	F := make([]bool, g.n)
	for k := 0; k < g.n; k++ {
		F[k] = M.SRC[k] || in[g.typ[k]]
	}
	M.flagsC[kk] = F
	return F
}

func (M *Model) dirty(F, ch []bool) []bool {
	g := M.g
	dy := make([]bool, g.n)
	for _, k := range g.topo {
		for _, d := range g.deps(k) {
			v := dy[d]
			if F[d] {
				v = ch[d]
			}
			if v {
				dy[k] = true
				break
			}
		}
	}
	return dy
}

type Entries map[string][][]string

func (M *Model) simulate(name string, H *Layout, entries Entries, rootstops [][]string, ch []bool, local []bool, verbose, srcdeep bool, root int32) string {
	g := M.g
	all := [][]string{{}}
	all = append(all, rootstops...)
	for _, v := range entries {
		all = append(all, v...)
	}
	dy := map[string][]bool{}
	seen := map[string][]bool{}
	for _, s := range all {
		kk := key(s)
		if _, ok := dy[kk]; !ok {
			dy[kk] = M.dirty(M.flags(s), ch)
			seen[kk] = make([]bool, g.n)
		}
	}
	vis := make([]bool, g.n)
	st := []int32{root}
	var res, comp, loc, writes int64
	bytype := map[uint16]int64{}
	firstSeen := map[uint16]int{}
	stage := map[string]int64{}
	var q []int32
	pushCut := func(k int32, s []string) {
		F := M.flags(s)
		sn := seen[key(s)]
		q = append(q[:0], k)
		for len(q) > 0 {
			x := q[len(q)-1]
			q = q[:len(q)-1]
			for _, d := range g.deps(x) {
				if F[d] {
					st = append(st, d)
				} else if !sn[d] {
					sn[d] = true
					q = append(q, d)
				}
			}
		}
	}
	empty := [][]string{{}}
	for len(st) > 0 {
		k := st[len(st)-1]
		st = st[:len(st)-1]
		if vis[k] || g.ov[k] {
			continue
		}
		vis[k] = true
		deps := g.deps(k)
		if len(deps) == 0 {
			continue
		}
		if local[k] {
			loc++
			st = append(st, deps...)
			continue
		}
		if _, ok := firstSeen[g.typ[k]]; !ok {
			firstSeen[g.typ[k]] = len(firstSeen)
		}
		bytype[g.typ[k]]++
		res++
		hit := false
		var stops [][]string
		if k == root {
			stops = rootstops
		} else {
			stops = entries[g.vocab[g.typ[k]]]
		}
		if M.SRC[k] && k != root {
			if srcdeep {
				stops = empty
			} else {
				stops = nil
			}
		}
		for _, s := range stops {
			res++
			pushCut(k, s)
			stage["deep"]++
			if !dy[key(s)][k] {
				hit = true
				break
			}
			writes++
		}
		if hit {
			continue
		}
		res++
		hk := H.get(k)
		st = append(st, hk...)
		stage["graphlet"]++
		anyc := false
		for _, h := range hk {
			if ch[h] {
				anyc = true
				break
			}
		}
		if !anyc {
			continue
		}
		res++
		st = append(st, deps...)
		stage["value"]++
		writes += 2
		for _, d := range deps {
			if ch[d] {
				comp++
				break
			}
		}
	}
	var visited int64
	for _, v := range bytype {
		visited += v
	}
	// stages dict in insertion order as Python would print it: order of first occurrence
	r := fmt.Sprintf("%-44s resolves=%7d cached-keys-visited=%6d local=%5d recomputed=%5d new-deep-entries=%5d stages=%s", name, res, visited, loc, comp, writes, stagesStr(stage, rootstops, k0(root, g, M, entries, srcdeep)))
	if verbose {
		type kv struct {
			t string
			c int64
			o int
		}
		var l []kv
		for t, c := range bytype {
			l = append(l, kv{g.vocab[t], c, firstSeen[t]})
		}
		sort.SliceStable(l, func(i, j int) bool {
			if l[i].c != l[j].c {
				return l[i].c > l[j].c
			}
			return l[i].o < l[j].o
		})
		if len(l) > 9 {
			l = l[:9]
		}
		var b []string
		for _, x := range l {
			b = append(b, fmt.Sprintf("('%s', %d)", x.t, x.c))
		}
		r += "\n      visited: [" + strings.Join(b, ", ") + "]"
	}
	return r
}

// The first stage counted in sim_final is the root's: 'deep' if the root has stop sets, else 'graphlet'.
func k0(root int32, g *Graph, M *Model, e Entries, srcdeep bool) bool { return true }

func stagesStr(stage map[string]int64, rootstops [][]string, _ bool) string {
	order := []string{"graphlet", "value"}
	if len(rootstops) > 0 {
		order = []string{"deep", "graphlet", "value"}
	}
	var b []string
	for _, s := range order {
		if v, ok := stage[s]; ok {
			b = append(b, fmt.Sprintf("'%s': %d", s, v))
		}
	}
	// a stage first seen out of the usual order is still printed; Python prints dict insertion order
	for s, v := range stage {
		found := false
		for _, o := range order {
			if o == s {
				found = true
			}
		}
		if !found {
			b = append(b, fmt.Sprintf("'%s': %d", s, v))
		}
	}
	return "{" + strings.Join(b, ", ") + "}"
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ";") }
func (m *multiFlag) Set(s string) error { *m = append(*m, s); return nil }

func main() {
	var scens multiFlag
	layouts := flag.Bool("layouts", false, "print layout lines (computes the Q1 variant)")
	noop := flag.Bool("noop", false, "run the no-op scenario")
	build := flag.String("build", "", "changed set to add sim_final's synthetic BUILD scenarios to")
	only := flag.String("only", "", "comma-separated configuration name prefixes to print")
	m := flag.Int("m", 64, "p92 m")
	flag.Var(&scens, "scen", "NAME=changed.bin")
	flag.Parse()
	t0 := time.Now()
	g := load(flag.Arg(0))
	fmt.Fprintf(os.Stderr, "loaded n=%d m=%d in %v\n", g.n, len(g.ind), time.Since(t0))
	M := &Model{g: g, tix: map[string]uint16{}, flagsC: map[string][]bool{}}
	for i, t := range g.vocab {
		M.tix[t] = uint16(i)
	}
	n := g.n
	ST, ok := M.tix["SourceTree"]
	if !ok {
		ST = 65535
	}
	M.SRC = make([]bool, n)
	M.narrow = make([]bool, n)
	M.no = make([]bool, n)
	for k := 0; k < n; k++ {
		isST := g.typ[k] == ST
		M.SRC[k] = isST || g.lk[k] || g.ov[k]
		if isST {
			anyST, all := false, true
			for _, d := range g.deps(int32(k)) {
				if g.typ[d] == ST {
					anyST = true
				}
				if !(g.typ[d] == ST || g.lk[d]) {
					all = false
				}
			}
			M.narrow[k] = anyST && all
		}
	}
	root := int32(-1)
	for k := 0; k < n; k++ {
		if g.pip[k+1] == g.pip[k] {
			root = int32(k)
			break
		}
	}
	R := []string{"ModuleExtensionRepos", "PackagesAtAndBelow", "FilesInPackage"}
	P := append(append([]string{}, R...), "Package", "CompiledBzlFile")
	cat := func(a []string, b ...string) []string { return append(append([]string{}, a...), b...) }
	Q2c := Entries{}
	for _, t := range R {
		Q2c[t] = [][]string{{}}
	}
	Q2c["Package"] = [][]string{R}
	Q2c["CompiledBzlFile"] = [][]string{R}
	Q2c["ConfiguredTarget"] = [][]string{P}
	Q2c["TargetActionResult"] = [][]string{cat(P, "ConfiguredTarget", "TargetActionResult")}
	Q2cRoot := [][]string{{}, P, cat(P, "ConfiguredTarget", "TargetActionResult")}
	mayAll := make([]bool, n)
	for i := range mayAll {
		mayAll[i] = true
	}
	mayExcl := func(types []string) []bool {
		in := make([]bool, len(g.vocab))
		for _, t := range types {
			if i, ok := M.tix[t]; ok {
				in[i] = true
			}
		}
		v := make([]bool, n)
		for k := 0; k < n; k++ {
			v[k] = !(M.SRC[k] || in[g.typ[k]])
		}
		return v
	}
	t1 := time.Now()
	H0 := p92(g, *m, mayAll)
	debug.FreeOSMemory()
	fmt.Fprintf(os.Stderr, "p92 #92 %v\n", time.Since(t1))
	t1 = time.Now()
	H2 := p92(g, *m, mayExcl(cat(P, "TargetActionResult", "ConfiguredTarget")))
	debug.FreeOSMemory()
	fmt.Fprintf(os.Stderr, "p92 Q2 %v\n", time.Since(t1))
	stats := func(nm string, L *Layout) {
		inL := make([]bool, n)
		st := []int32{root}
		cnt := 0
		var sumH, nest int64
		var cp uint64
		for len(st) > 0 {
			k := st[len(st)-1]
			st = st[:len(st)-1]
			if inL[k] || g.ov[k] {
				continue
			}
			inL[k] = true
			cnt++
			sumH += int64(L.Hln[k])
			st = append(st, L.get(k)...)
		}
		for k := 0; k < n; k++ {
			nest += int64(L.Nlen[k])
			cp += L.Nsz[k]
		}
		fmt.Printf("  layout %s: top-down lookups without deep entries=%d nested entries=%d copyMB=%.0f sum|H|=%d\n", nm, cnt, nest, float64(cp)/1e6, sumH)
	}
	type scen struct {
		name string
		ch   []bool
	}
	var sc []scen
	if *noop {
		sc = append(sc, scen{"NO-OP / unread file changed (no whole-build entry)", make([]bool, n)})
	}
	var firstCh []bool
	for _, s := range scens {
		i := strings.Index(s, "=")
		ch := loadChanged(s[i+1:], n)
		if firstCh == nil {
			firstCh = ch
		}
		sc = append(sc, scen{s[:i], ch})
	}
	if *build != "" {
		base := loadChanged(*build, n)
		if firstCh == nil {
			firstCh = base
		}
		PK, CT, TG := M.tix["Package"], M.tix["ConfiguredTarget"], M.tix["Target"]
		var cand []int32
		for k := 0; k < n; k++ {
			if g.typ[k] == PK {
				cand = append(cand, int32(k))
			}
		}
		sort.SliceStable(cand, func(i, j int) bool { return len(g.pars(cand[i])) < len(g.pars(cand[j])) })
		for _, pk := range []int32{cand[len(cand)/2], cand[int(float64(len(cand))*0.9)]} {
			for _, allt := range []bool{false, true} {
				var tg []int32
				for _, p := range g.pars(pk) {
					if g.typ[p] == TG {
						tg = append(tg, p)
					}
				}
				if !allt {
					best, bc := int32(-1), -1
					for _, t := range tg {
						c := 0
						for _, p := range g.pars(t) {
							if g.typ[p] == CT {
								c++
							}
						}
						if c > bc {
							best, bc = t, c
						}
					}
					tg = []int32{best}
				}
				ch := append([]bool(nil), base...)
				ch[pk] = true
				nc := 0
				for _, t := range tg {
					ch[t] = true
					for _, p := range g.pars(t) {
						if g.typ[p] == CT {
							ch[p] = true
							nc++
						}
					}
				}
				sc = append(sc, scen{fmt.Sprintf("BUILD EDIT synthetic: 1 Package, %d Target, %d ConfiguredTarget values changed", len(tg), nc), ch})
			}
		}
	}
	if firstCh != nil {
		dsrc := M.dirty(M.SRC, firstCh)
		c := 0
		PK := M.tix["Package"]
		for k := 0; k < n; k++ {
			if g.typ[k] == PK && dsrc[k] {
				c++
			}
		}
		fmt.Printf("src-dirty Packages in recorded edit: %d\n", c)
	}
	if *layouts {
		H1 := p92(g, *m, mayExcl(cat(P, "TargetActionResult")))
		stats("#92 as is", H0)
		stats("frontier Q1 never nested", H1)
		stats("frontier Q2 never nested", H2)
		H1 = nil
	}
	want := func(nm string) bool {
		if *only == "" {
			return true
		}
		for _, p := range strings.Split(*only, ",") {
			if strings.HasPrefix(nm, p) {
				return true
			}
		}
		return false
	}
	for _, s := range sc {
		fmt.Printf("--- %s\n", s.name)
		run := func(nm string, H *Layout, e Entries, rs [][]string, local []bool, verbose, srcdeep bool) {
			if !want(nm) {
				return
			}
			t := time.Now()
			fmt.Println(M.simulate(nm, H, e, rs, s.ch, local, verbose, srcdeep, root))
			fmt.Fprintf(os.Stderr, "  %s: %v\n", nm, time.Since(t))
		}
		run("today (#92 m=64)", H0, Entries{}, nil, M.no, false, false)
		run("stage 2: frontier never nested, no deep entries", H2, Entries{}, nil, M.no, false, false)
		run("stage 3: + requested key at source cut", H2, Entries{}, [][]string{{}}, M.no, false, false)
		run("(stage 4 entries but frontier still nested as in #92)", H0, Q2c, Q2cRoot, M.narrow, false, true)
		run("stage 4: + frontier deep entries (Q2c)", H2, Q2c, Q2cRoot, M.no, false, true)
		run("stage 5: + narrowing local (Q2c)", H2, Q2c, Q2cRoot, M.narrow, true, true)
	}
	fmt.Fprintf(os.Stderr, "total %v\n", time.Since(t0))
}
