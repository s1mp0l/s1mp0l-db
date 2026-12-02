package txn

import (
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
)

// fakeOracle: running xids and committed xids; everything else finished
// without committing (aborted or crashed).
type fakeOracle struct {
	running   map[uint64]bool
	committed map[uint64]bool
}

func (o fakeOracle) IsInProgress(xid uint64) bool { return o.running[xid] }
func (o fakeOracle) DidCommit(xid uint64) (bool, error) {
	if o.running[xid] {
		// The commit-log bit of a running transaction is never set
		// except transiently during commit; make misuse visible.
		return false, nil
	}
	return o.committed[xid], nil
}

// The scenario used by all table tests:
//
//	snapshot xmin=100 xmax=200 xip=[100 150], own xid 120, curcid 5
//	50, 99, 130, 150, 200, 210: committed (150 after the snapshot, 200
//	and 210 started after it)
//	60, 140: aborted; 70: crashed (neither); 100, 220: running
const (
	own        = 120
	committed  = 50
	committed2 = 130 // finished before the snapshot, inside [xmin, xmax)
	commLate   = 150 // in xip, committed since
	commFuture = 210 // >= xmax
	aborted    = 60
	aborted2   = 140
	crashed    = 70
	running    = 100
	running2   = 220
)

var oracle = fakeOracle{
	running:   map[uint64]bool{running: true, running2: true, own: true},
	committed: map[uint64]bool{committed: true, 99: true, committed2: true, commLate: true, 200: true, commFuture: true},
}

func snap() *Snapshot {
	return &Snapshot{Xmin: 100, Xmax: 200, Xip: []uint64{100, own, 150}, CurXID: own, CurCID: 5}
}

const (
	xminC = tuple.InfomaskXminCommitted
	xminI = tuple.InfomaskXminInvalid
	xmaxC = tuple.InfomaskXmaxCommitted
	xmaxI = tuple.InfomaskXmaxInvalid
	lockO = tuple.InfomaskXmaxLockOnly
	updtd = tuple.InfomaskUpdated
)

// hdr builds a header: no xmax means XmaxInvalid as set by the heap on
// insert.
func hdr(xmin uint64, cmin uint32, xmax uint64, cmax uint32, flags tuple.Infomask) Header {
	h := Header{Xmin: xmin, Cmin: cmin, Xmax: xmax, Cmax: cmax, Infomask: flags,
		Ctid: tuple.TID{Block: 1, Offset: 1}}
	if xmax == 0 {
		h.Infomask |= xmaxI
	}
	if flags&updtd != 0 {
		h.Ctid = tuple.TID{Block: 2, Offset: 7}
	}
	return h
}

func TestSatisfiesMVCC(t *testing.T) {
	cases := []struct {
		name    string
		h       Header
		visible bool
		hints   tuple.Infomask
	}{
		// Xmin of other transactions.
		{"xmin committed long ago", hdr(committed, 0, 0, 0, 0), true, xminC},
		{"xmin committed below snapshot xmin", hdr(99, 0, 0, 0, 0), true, xminC},
		{"xmin committed inside [xmin,xmax), not in xip", hdr(committed2, 0, 0, 0, 0), true, xminC},
		{"xmin with committed hint", hdr(committed, 0, 0, 0, xminC), true, 0},
		{"xmin aborted", hdr(aborted, 0, 0, 0, 0), false, xminI},
		{"xmin aborted inside [xmin,xmax)", hdr(aborted2, 0, 0, 0, 0), false, xminI},
		{"xmin crashed", hdr(crashed, 0, 0, 0, 0), false, xminI},
		{"xmin invalid hint", hdr(committed, 0, 0, 0, xminI), false, 0},
		{"xmin invalid xid", hdr(0, 0, 0, 0, 0), false, 0},
		{"xmin running (in xip, == snapshot xmin)", hdr(running, 0, 0, 0, 0), false, 0},
		{"xmin in xip, committed since", hdr(commLate, 0, 0, 0, 0), false, 0},
		{"xmin in xip, committed since, hinted", hdr(commLate, 0, 0, 0, xminC), false, 0},
		{"xmin == snapshot xmax, committed", hdr(200, 0, 0, 0, 0), false, 0},
		{"xmin above xmax, committed", hdr(commFuture, 0, 0, 0, xminC), false, 0},
		{"xmin above xmax, running", hdr(running2, 0, 0, 0, 0), false, 0},
		{"bootstrap xmin", hdr(BootstrapXID, 0, 0, 0, 0), true, xminC},
		{"frozen xmin", hdr(FrozenXID, 0, 0, 0, 0), true, xminC},

		// Own inserts.
		{"own insert by earlier command", hdr(own, 3, 0, 0, 0), true, 0},
		{"own insert by current command", hdr(own, 5, 0, 0, 0), false, 0},
		{"own insert by later command", hdr(own, 7, 0, 0, 0), false, 0},
		{"own insert, own delete earlier", hdr(own, 3, own, 4, 0), false, 0},
		{"own insert, own delete by current command", hdr(own, 3, own, 5, 0), true, 0},
		{"own insert, own update earlier", hdr(own, 3, own, 4, updtd), false, 0},
		{"own insert, own lock", hdr(own, 3, own, 4, lockO), true, 0},
		{"own insert, xmax aborted-invalid hint", hdr(own, 3, aborted, 4, xmaxI), true, 0},

		// Xmax.
		{"own delete earlier", hdr(committed, 0, own, 4, 0), false, xminC},
		{"own delete by current command", hdr(committed, 0, own, 5, xminC), true, 0},
		{"own delete by later command", hdr(committed, 0, own, 9, xminC), true, 0},
		{"own lock", hdr(committed, 0, own, 4, xminC|lockO), true, 0},
		{"deleted by committed", hdr(committed, 0, committed2, 0, 0), false, xminC | xmaxC},
		{"deleted by committed, hinted", hdr(committed, 0, committed2, 0, xminC|xmaxC), false, 0},
		{"updated by committed", hdr(committed, 0, committed, 0, xminC|updtd), false, xmaxC},
		{"deleted by aborted", hdr(committed, 0, aborted2, 0, xminC), true, xmaxI},
		{"deleted by crashed", hdr(committed, 0, crashed, 0, xminC), true, xmaxI},
		{"deleted by running", hdr(committed, 0, running, 0, 0), true, xminC},
		{"deleted by running above xmax", hdr(committed, 0, running2, 0, xminC), true, 0},
		{"deleted by xip member committed since", hdr(committed, 0, commLate, 0, xminC), true, 0},
		{"deleted by xip member, xmax hinted", hdr(committed, 0, commLate, 0, xminC|xmaxC), true, 0},
		{"deleted by xid >= xmax, committed", hdr(committed, 0, commFuture, 0, xminC), true, 0},
		{"deleted by xid == xmax, committed", hdr(committed, 0, 200, 0, xminC), true, 0},
		{"xmax invalid hint", hdr(committed, 0, committed2, 0, xminC|xmaxI), true, 0},
		{"locked by committed", hdr(committed, 0, committed2, 0, xminC|lockO), true, 0},
		{"locked by running", hdr(committed, 0, running, 0, xminC|lockO), true, 0},
		{"locked by aborted", hdr(committed, 0, aborted, 0, xminC|lockO), true, 0},
		{"inserted and deleted by xip member", hdr(commLate, 0, commLate, 0, 0), false, 0},
		{"insert invisible, delete committed", hdr(running, 0, committed2, 0, 0), false, 0},
	}
	for _, c := range cases {
		vis, hints, err := SatisfiesMVCC(c.h, snap(), oracle)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if vis != c.visible || hints != c.hints {
			t.Errorf("%s: visible=%v hints=%#x, want visible=%v hints=%#x", c.name, vis, hints, c.visible, c.hints)
		}
	}
}

func TestSatisfiesUpdate(t *testing.T) {
	newer := tuple.TID{Block: 2, Offset: 7}
	cases := []struct {
		name  string
		h     Header
		res   TMResult
		xmax  uint64
		hints tuple.Infomask
	}{
		{"committed, no xmax", hdr(committed, 0, 0, 0, 0), TMOk, 0, xminC},
		{"committed (hint), no xmax", hdr(committed, 0, 0, 0, xminC), TMOk, 0, 0},
		{"xmin running", hdr(running, 0, 0, 0, 0), TMInvisible, 0, 0},
		{"xmin aborted", hdr(aborted, 0, 0, 0, 0), TMInvisible, 0, xminI},
		{"xmin crashed", hdr(crashed, 0, 0, 0, 0), TMInvisible, 0, xminI},
		{"xmin invalid hint", hdr(committed, 0, 0, 0, xminI), TMInvisible, 0, 0},
		// The snapshot does not matter: a later commit is Ok.
		{"xmin committed after a snapshot", hdr(commFuture, 0, 0, 0, 0), TMOk, 0, xminC},

		{"own insert earlier", hdr(own, 3, 0, 0, 0), TMOk, 0, 0},
		{"own insert by current command", hdr(own, 5, 0, 0, 0), TMInvisible, 0, 0},
		{"own insert, own delete by current command", hdr(own, 3, own, 5, 0), TMSelfModified, own, 0},
		{"own insert, own update by later command", hdr(own, 3, own, 6, updtd), TMSelfModified, own, 0},
		{"own insert, own delete earlier", hdr(own, 3, own, 4, 0), TMInvisible, own, 0},
		{"own insert, own lock", hdr(own, 3, own, 4, lockO), TMOk, own, 0},

		{"being deleted", hdr(committed, 0, running, 0, xminC), TMBeingModified, running, 0},
		{"being updated", hdr(committed, 0, running, 0, xminC|updtd), TMBeingModified, running, 0},
		{"being locked", hdr(committed, 0, running, 0, xminC|lockO), TMBeingModified, running, 0},
		{"deleted by committed", hdr(committed, 0, committed2, 0, xminC), TMDeleted, committed2, xmaxC},
		{"updated by committed", hdr(committed, 0, committed2, 0, xminC|updtd), TMUpdated, committed2, xmaxC},
		{"updated by committed, hinted", hdr(committed, 0, committed2, 0, xminC|updtd|xmaxC), TMUpdated, committed2, 0},
		{"deleted by committed, hinted", hdr(committed, 0, committed2, 0, xminC|xmaxC), TMDeleted, committed2, 0},
		{"deleted by aborted", hdr(committed, 0, aborted, 0, xminC), TMOk, aborted, xmaxI},
		{"updated by crashed", hdr(committed, 0, crashed, 0, xminC|updtd), TMOk, crashed, xmaxI},
		{"locked by committed", hdr(committed, 0, committed2, 0, xminC|lockO), TMOk, committed2, xmaxI},
		{"locked by aborted", hdr(committed, 0, aborted, 0, xminC|lockO), TMOk, aborted, xmaxI},
		{"xmax invalid hint", hdr(committed, 0, running, 0, xminC|xmaxI), TMOk, running, 0},
		{"own delete by current command", hdr(committed, 0, own, 5, xminC), TMSelfModified, own, 0},
		{"own delete earlier", hdr(committed, 0, own, 2, xminC), TMInvisible, own, 0},
		{"own lock", hdr(committed, 0, own, 2, xminC|lockO), TMOk, own, 0},
	}
	for _, c := range cases {
		r, err := SatisfiesUpdate(c.h, own, 5, oracle)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if r.Result != c.res || r.Hints != c.hints || (c.res != TMOk && c.res != TMInvisible && r.Xmax != c.xmax) {
			t.Errorf("%s: %s xmax=%d hints=%#x, want %s xmax=%d hints=%#x", c.name, r.Result, r.Xmax, r.Hints, c.res, c.xmax, c.hints)
		}
		if r.Result == TMUpdated && r.Ctid != newer {
			t.Errorf("%s: ctid %v, want %v", c.name, r.Ctid, newer)
		}
		if r.Result == TMSelfModified && r.Cmax != c.h.Cmax {
			t.Errorf("%s: cmax %d", c.name, r.Cmax)
		}
	}
	// Without an XID nothing is "own".
	if r, _ := SatisfiesUpdate(hdr(own, 3, 0, 0, 0), 0, 5, oracle); r.Result != TMInvisible {
		t.Errorf("no xid: own-looking running insert: %s", r.Result)
	}
}

func TestSatisfiesDirtyAndSelf(t *testing.T) {
	cases := []struct {
		name          string
		h             Header
		dirty         bool
		wXmin, wXmax  uint64
		self          bool
		hints         tuple.Infomask
		selfHintsSame bool
	}{
		{"committed", hdr(committed, 0, 0, 0, 0), true, 0, 0, true, xminC, true},
		{"insert running", hdr(running, 0, 0, 0, 0), true, running, 0, false, 0, true},
		{"insert aborted", hdr(aborted, 0, 0, 0, 0), false, 0, 0, false, xminI, true},
		{"own insert, any cid", hdr(own, 9, 0, 0, 0), true, 0, 0, true, 0, true},
		{"own insert and delete", hdr(own, 1, own, 9, 0), false, 0, 0, false, 0, true},
		{"delete running", hdr(committed, 0, running, 0, xminC), true, 0, running, true, 0, true},
		{"delete committed", hdr(committed, 0, committed2, 0, xminC), false, 0, 0, false, xmaxC, true},
		{"delete aborted", hdr(committed, 0, aborted, 0, xminC), true, 0, 0, true, xmaxI, true},
		{"own delete", hdr(committed, 0, own, 9, xminC), false, 0, 0, false, 0, true},
		{"locked by running", hdr(committed, 0, running, 0, xminC|lockO), true, 0, 0, true, 0, true},
		{"deleted, hinted", hdr(committed, 0, committed2, 0, xminC|xmaxC), false, 0, 0, false, 0, true},
	}
	for _, c := range cases {
		r, err := SatisfiesDirty(c.h, own, oracle)
		if err != nil {
			t.Fatal(err)
		}
		if r.Visible != c.dirty || r.XminInProgress != c.wXmin || r.XmaxInProgress != c.wXmax || r.Hints != c.hints {
			t.Errorf("dirty %s: %+v", c.name, r)
		}
		vis, hints, err := SatisfiesSelf(c.h, own, oracle)
		if err != nil {
			t.Fatal(err)
		}
		if vis != c.self || hints != c.hints {
			t.Errorf("self %s: visible=%v hints=%#x", c.name, vis, hints)
		}
	}
}

func TestXidInSnapshot(t *testing.T) {
	s := snap()
	for xid, want := range map[uint64]bool{1: false, 99: false, 100: true, 101: false, 120: true, 149: false,
		150: true, 199: false, 200: true, 1 << 40: true} {
		if got := s.XidInSnapshot(xid); got != want {
			t.Errorf("XidInSnapshot(%d) = %v", xid, got)
		}
	}
	if !s.IsCurrent(own) || s.IsCurrent(0) || s.IsCurrent(running) {
		t.Error("IsCurrent")
	}
}
