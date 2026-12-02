package btree

import (
	"fmt"
	"io"
	"slices"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Bound is one end of a scan range: a prefix of the key columns (one or
// more leading columns) and whether entries whose leading columns equal
// Key are included. NULL values in Key compare according to the column's
// NULL ordering (so IS NULL can be expressed with a NULL bound).
type Bound struct {
	Key       []types.Datum
	Inclusive bool
}

// ScanOptions describes an index scan. A nil bound means unbounded. An
// equality condition on leading columns is expressed as Lower = Upper =
// {Key: values, Inclusive: true}.
type ScanOptions struct {
	Lower, Upper *Bound
	// Backward returns entries in descending key order.
	Backward bool
}

// Entry is an index entry: a key and the heap TID it points to.
type Entry struct {
	Key []types.Datum
	TID tuple.TID
}

// Scan is an iterator over index entries in key order (key, then heap
// TID). It is not safe for concurrent use.
//
// A scan reads one leaf page at a time: under a share lock it copies all
// entries of the page that are within the bounds, remembers the page's
// right-link (forward) or its first entry (backward), and releases the
// page. No lock or pin is held between calls to Next. This makes scans
// safe against concurrent splits (PostgreSQL's _bt_readpage/_bt_steppage):
// entries only ever move right, into pages created between the page just
// read and its old right sibling, so following the remembered right-link
// neither misses entries that existed when the page was read nor returns
// any entry twice. Backward scans re-descend from the root to find the
// last entry below the first entry of the page just read, which is equally
// immune to splits. Entries inserted concurrently may or may not be
// returned; the caller's MVCC snapshot decides which heap tuples count.
type Scan struct {
	ix          *Index
	backward    bool
	lower       *scanKey // forward: start key; backward: stop when item < lower
	upper       *scanKey // forward: stop when item > upper; backward: start key
	entries     []Entry
	pos         int
	started     bool
	done        bool
	next        page.BlockNumber // forward: next page to read
	firstOfPage []byte           // backward: first item of the page last read
}

// Scan starts an index scan.
func (ix *Index) Scan(opts ScanOptions) (*Scan, error) {
	s := &Scan{ix: ix, backward: opts.Backward}
	if b := opts.Lower; b != nil {
		if err := ix.kd.checkComparable(b.Key); err != nil {
			return nil, err
		}
		// Lower bound: entries >= (key, -inf) if inclusive, > (key, +inf)
		// otherwise.
		s.lower = &scanKey{vals: b.Key, nextKey: !b.Inclusive}
	}
	if b := opts.Upper; b != nil {
		if err := ix.kd.checkComparable(b.Key); err != nil {
			return nil, err
		}
		// Upper bound: entries <= (key, +inf) if inclusive, < (key, -inf)
		// otherwise.
		s.upper = &scanKey{vals: b.Key, nextKey: b.Inclusive}
	}
	return s, nil
}

// belowLower reports whether item it lies below the lower bound.
func (s *Scan) belowLower(it []byte) bool {
	return s.lower != nil && s.ix.compare(s.lower, it) > 0
}

// aboveUpper reports whether item it lies above the upper bound.
func (s *Scan) aboveUpper(it []byte) bool {
	return s.upper != nil && s.ix.compare(s.upper, it) < 0
}

// Next returns the next entry, or io.EOF at the end of the scan.
func (s *Scan) Next() (Entry, error) {
	for s.pos >= len(s.entries) {
		if s.done {
			return Entry{}, io.EOF
		}
		var err error
		if s.backward {
			err = s.readBackward()
		} else {
			err = s.readForward()
		}
		if err != nil {
			s.done = true
			return Entry{}, err
		}
	}
	e := s.entries[s.pos]
	s.pos++
	return e, nil
}

// Close ends the scan. It holds no resources between calls to Next, so
// Close only makes further Next calls return io.EOF.
func (s *Scan) Close() { s.done, s.entries, s.pos = true, nil, 0 }

func (s *Scan) decode(it []byte, tid tuple.TID) (Entry, error) {
	key := make([]types.Datum, len(s.ix.kd.Columns))
	if err := s.ix.kd.decodeKey(itemKey(it), key); err != nil {
		return Entry{}, err
	}
	return Entry{Key: key, TID: tid}, nil
}

func (s *Scan) readForward() error {
	var (
		buf *buffer.Buffer
		err error
		off page.OffsetNumber
	)
	if !s.started {
		s.started = true
		sk := s.lower
		if sk == nil {
			sk = &scanKey{inf: -1}
		}
		if buf, _, err = s.ix.search(sk, false, false); err != nil {
			return err
		}
		off, _ = s.ix.leafPosition(buf.Page(), sk)
	} else {
		if buf, err = s.ix.readLocked(s.next, buffer.LockShared); err != nil {
			return err
		}
		off = firstData(buf.Page())
	}
	defer buf.UnlockRelease()
	p := buf.Page()
	if !isLeaf(p) {
		return fmt.Errorf("%w: block %d: scan reached a non-leaf page", ErrCorrupt, buf.Block())
	}
	s.entries, s.pos = s.entries[:0], 0
	for max := p.MaxOffset(); off <= max; off++ {
		it := p.Item(off)
		if s.aboveUpper(it) {
			s.done = true
			return nil
		}
		if p.ItemID(off).IsDead() {
			continue
		}
		e, err := s.decode(it, itemTID(it))
		if err != nil {
			return err
		}
		s.entries = append(s.entries, e)
	}
	if isRightmost(p) || s.aboveUpper(p.Item(hikeyOff)) {
		// Every entry to the right is >= the high key.
		s.done = true
		return nil
	}
	s.next = pRight(p)
	return nil
}

func (s *Scan) readBackward() error {
	var sk *scanKey
	strict := false
	if !s.started {
		s.started = true
		sk = s.upper
		if sk == nil {
			sk = &scanKey{inf: 1}
		}
	} else {
		// The last entry before the first entry of the previous page.
		key := make([]types.Datum, len(s.ix.kd.Columns))
		if err := s.ix.kd.decodeKey(itemKey(s.firstOfPage), key); err != nil {
			return err
		}
		sk = &scanKey{vals: key, tid: itemTID(s.firstOfPage), hasTID: true}
		strict = true
	}
	buf, _, err := s.ix.search(sk, false, strict)
	if err != nil {
		return err
	}
	defer buf.UnlockRelease()
	p := buf.Page()
	s.entries, s.pos = s.entries[:0], 0
	fd, max := firstData(p), p.MaxOffset()
	// Entries strictly below sk, in descending order.
	for off := max; off >= fd; off-- {
		it := p.Item(off)
		if s.ix.compare(sk, it) <= 0 {
			continue
		}
		if s.belowLower(it) {
			s.done = true
			break
		}
		if p.ItemID(off).IsDead() {
			continue
		}
		e, err := s.decode(it, itemTID(it))
		if err != nil {
			return err
		}
		s.entries = append(s.entries, e)
	}
	if s.done {
		return nil
	}
	if pLeft(p) == page.InvalidBlockNumber {
		s.done = true
		return nil
	}
	if fd > max {
		return fmt.Errorf("%w: block %d: empty non-leftmost leaf", ErrCorrupt, buf.Block())
	}
	first := p.Item(fd)
	if s.firstOfPage != nil && s.ix.compare(sk, first) <= 0 {
		// No progress: the page holds no entry below the previous
		// page's first entry, which the "first entry = low key"
		// invariant rules out.
		return fmt.Errorf("%w: block %d: backward scan made no progress", ErrCorrupt, buf.Block())
	}
	s.firstOfPage = slices.Clone(first)
	return nil
}
