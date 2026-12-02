package btree

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// ErrDuplicateEntry is returned by Insert when the index already contains
// exactly the same key and heap TID.
var ErrDuplicateEntry = errors.New("btree: index entry already exists")

// Index is an open B+tree index. It is safe for concurrent use by many
// goroutines.
type Index struct {
	e    *xlog.Engine
	pool *buffer.Pool
	rel  smgr.RelFileID
	kd   *KeyDesc
}

// Create creates a new, empty, WAL-logged index in relation file rel: the
// main fork is created (xlog.Engine.CreateRelFork) and the metapage and an
// empty root leaf are written and logged as full-page images.
func Create(e *xlog.Engine, rel smgr.RelFileID, kd *KeyDesc) (*Index, error) {
	return Build(e, rel, kd, nil, nil)
}

// Open opens the existing index in relation file rel.
func Open(e *xlog.Engine, rel smgr.RelFileID, kd *KeyDesc) (*Index, error) {
	if err := kd.validate(); err != nil {
		return nil, err
	}
	if ok, err := e.Smgr().Exists(rel, smgr.MainFork); err != nil {
		return nil, fmt.Errorf("btree: open: %w", err)
	} else if !ok {
		return nil, fmt.Errorf("btree: open rel %d: %w", rel, fs.ErrNotExist)
	}
	ix := &Index{e: e, pool: e.Pool(), rel: rel, kd: kd}
	if _, _, err := ix.getRoot(); err != nil {
		return nil, err
	}
	return ix, nil
}

// RelFileID returns the index's relation file.
func (ix *Index) RelFileID() smgr.RelFileID { return ix.rel }

// KeyDesc returns the index's key descriptor.
func (ix *Index) KeyDesc() *KeyDesc { return ix.kd }

func (ix *Index) read(blk page.BlockNumber) (*buffer.Buffer, error) {
	buf, err := ix.pool.ReadBuffer(ix.rel, smgr.MainFork, blk, buffer.ReadNormal)
	if err != nil {
		return nil, fmt.Errorf("btree: %w", err)
	}
	return buf, nil
}

// readLocked pins and locks a tree page and sanity-checks it.
func (ix *Index) readLocked(blk page.BlockNumber, mode buffer.LockMode) (*buffer.Buffer, error) {
	buf, err := ix.read(blk)
	if err != nil {
		return nil, err
	}
	buf.Lock(mode)
	if err := checkTreePage(buf.Page(), blk); err != nil {
		buf.UnlockRelease()
		return nil, err
	}
	return buf, nil
}

// getRoot returns the root block and level from the metapage.
func (ix *Index) getRoot() (page.BlockNumber, uint32, error) {
	buf, err := ix.read(MetaBlock)
	if err != nil {
		return 0, 0, err
	}
	buf.Lock(buffer.LockShared)
	root, level, err := readMeta(buf.Page())
	buf.UnlockRelease()
	return root, level, err
}

// critical panics: like PostgreSQL, a failure to WAL-log a change already
// applied to shared buffers cannot be undone.
func critical(err error) {
	panic(fmt.Sprintf("btree: failure in critical section: %v", err))
}

func (ix *Index) logAndMark(rec *wal.Record, bufs []*buffer.Buffer, opts ...xlog.InsertOption) {
	lsn, err := ix.e.Insert(rec, bufs, opts...)
	if err != nil {
		critical(err)
	}
	xlog.MarkModified(lsn, bufs...)
}

// scanKey is a search key (PostgreSQL's BTScanInsert).
type scanKey struct {
	vals []types.Datum // a prefix of the key columns (all of them if hasTID)
	tid  tuple.TID
	// hasTID: the key is complete (all columns plus heap TID).
	hasTID bool
	// nextKey: for an incomplete key, the omitted trailing columns/TID
	// count as +infinity (else -infinity), so equal-prefix items compare
	// below (else above) the key.
	nextKey bool
	// inf: -1 or +1 makes the key compare below / above every item.
	inf int
}

// compare compares sk with index item it (<0: sk sorts first). The
// minus-infinity item compares below everything.
func (ix *Index) compare(sk *scanKey, it []byte) int {
	if isMinusInf(it) {
		return 1
	}
	if sk.inf != 0 {
		return sk.inf
	}
	if c := ix.kd.compareEncoded(sk.vals, itemKey(it)); c != 0 {
		return c
	}
	if !sk.hasTID {
		if sk.nextKey {
			return 1
		}
		return -1
	}
	return sk.tid.Compare(itemTID(it))
}

// beyondHighKey reports whether sk belongs to the right of page p (sk >=
// high key; with strict, sk > high key).
func (ix *Index) beyondHighKey(p page.Page, sk *scanKey, strict bool) bool {
	if isRightmost(p) {
		return false
	}
	c := ix.compare(sk, p.Item(hikeyOff))
	return c > 0 || (c == 0 && !strict)
}

// childOffset returns the offset of the downlink to follow on internal page
// p: the last item <= sk (< sk with strict).
func (ix *Index) childOffset(p page.Page, sk *scanKey, strict bool) page.OffsetNumber {
	lo, hi := firstData(p)+1, p.MaxOffset()+1
	// Invariant: items before lo are "<= sk", items from hi on are "> sk".
	for lo < hi {
		mid := lo + (hi-lo)/2
		c := ix.compare(sk, p.Item(mid))
		if c > 0 || (c == 0 && !strict) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo - 1
}

// leafPosition returns the offset of the first data item >= sk on leaf p,
// and whether that item equals sk.
func (ix *Index) leafPosition(p page.Page, sk *scanKey) (page.OffsetNumber, bool) {
	lo, hi := firstData(p), p.MaxOffset()+1
	for lo < hi {
		mid := lo + (hi-lo)/2
		if ix.compare(sk, p.Item(mid)) > 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, lo <= p.MaxOffset() && ix.compare(sk, p.Item(lo)) == 0
}

// stackEntry remembers an internal page visited during a descent and the
// offset of the downlink followed (PostgreSQL's BTStack).
type stackEntry struct {
	blk    page.BlockNumber
	off    page.OffsetNumber
	parent *stackEntry
}

// search descends from the root to the leaf page where sk belongs
// (PostgreSQL's _bt_search). Pages are share-locked one at a time; thanks
// to the Lehman–Yao right-links no lock coupling is needed: a page that
// split after its downlink was read is detected by comparing sk with its
// high key, and the search moves right. With write, the leaf is returned
// exclusively locked and incomplete splits found on the way are finished
// first; otherwise it is share-locked. The returned stack lists the
// internal pages visited (for inserting downlinks after a split). With
// strict, the search looks for the last item < sk instead of <= sk.
func (ix *Index) search(sk *scanKey, write, strict bool) (*buffer.Buffer, *stackEntry, error) {
	root, level, err := ix.getRoot()
	if err != nil {
		return nil, nil, err
	}
	mode := buffer.LockShared
	if write && level == 0 {
		mode = buffer.LockExclusive
	}
	buf, err := ix.readLocked(root, mode)
	if err != nil {
		return nil, nil, err
	}
	var stack *stackEntry
	for {
		buf, err = ix.moveRight(buf, mode, sk, write, strict, stack)
		if err != nil {
			return nil, nil, err
		}
		p := buf.Page()
		if isLeaf(p) {
			if write && buf.LockMode() != buffer.LockExclusive {
				// Only if the metapage was stale; relock and recheck.
				buf.Unlock()
				mode = buffer.LockExclusive
				buf.Lock(mode)
				continue
			}
			return buf, stack, nil
		}
		off := ix.childOffset(p, sk, strict)
		child := downlink(p.Item(off))
		childMode := buffer.LockShared
		if write && pLevel(p) == 1 {
			childMode = buffer.LockExclusive
		}
		stack = &stackEntry{blk: buf.Block(), off: off, parent: stack}
		buf.UnlockRelease()
		if buf, err = ix.readLocked(child, childMode); err != nil {
			return nil, nil, err
		}
		mode = childMode
	}
}

// moveRight follows right-links from buf (locked in mode) while sk lies
// beyond the page's high key (PostgreSQL's _bt_moveright). With write,
// incomplete splits are finished on the way; stack must then be the
// parent stack of buf's level.
func (ix *Index) moveRight(buf *buffer.Buffer, mode buffer.LockMode, sk *scanKey, write, strict bool, stack *stackEntry) (*buffer.Buffer, error) {
	for {
		p := buf.Page()
		if write && isIncomplete(p) {
			blk := buf.Block()
			if buf.LockMode() != buffer.LockExclusive {
				buf.Unlock()
				buf.Lock(buffer.LockExclusive)
				continue
			}
			if err := ix.finishSplit(buf, stack); err != nil {
				return nil, err
			}
			var err error
			if buf, err = ix.readLocked(blk, mode); err != nil {
				return nil, err
			}
			continue
		}
		if !ix.beyondHighKey(p, sk, strict) {
			return buf, nil
		}
		right := pRight(p)
		buf.UnlockRelease()
		var err error
		if buf, err = ix.readLocked(right, mode); err != nil {
			return nil, err
		}
	}
}

// Insert adds the entry (key, tid) to the index, without any uniqueness
// check. key must have one value per key column (Int4 values are accepted
// for Int8 columns). Inserting an identical (key, tid) entry twice fails
// with ErrDuplicateEntry.
//
// If an error occurs after the entry was placed on its leaf page (while
// completing a page split upwards), the entry is in the index and the
// split is left incomplete; the next insert passing by finishes it.
func (ix *Index) Insert(key []types.Datum, tid tuple.TID) error {
	vals, item, err := ix.makeEntry(key, tid)
	if err != nil {
		return err
	}
	sk := &scanKey{vals: vals, tid: tid, hasTID: true}
	buf, stack, err := ix.search(sk, true, false)
	if err != nil {
		return err
	}
	off, eq := ix.leafPosition(buf.Page(), sk)
	if eq {
		buf.UnlockRelease()
		return fmt.Errorf("%w: TID %s", ErrDuplicateEntry, tid)
	}
	return ix.insertOnPage(buf, off, item, stack, nil)
}

// makeEntry validates a key and builds its leaf item.
func (ix *Index) makeEntry(key []types.Datum, tid tuple.TID) ([]types.Datum, []byte, error) {
	if !tid.IsValid() {
		return nil, nil, fmt.Errorf("btree: invalid heap TID %s", tid)
	}
	vals, err := ix.kd.coerce(key)
	if err != nil {
		return nil, nil, err
	}
	item := makeLeafItem(tid, ix.kd.appendKey(nil, vals))
	if len(item) > MaxItemSize {
		return nil, nil, fmt.Errorf("%w: %d bytes, maximum is %d", ErrKeyTooLarge, len(item), MaxItemSize)
	}
	return vals, item, nil
}

// insertOnPage inserts item at offset off of buf's page (exclusively
// locked), splitting the page if it is full (PostgreSQL's _bt_insertonpg).
// child, if not nil, is the exclusively locked left half of an incomplete
// split whose downlink item is being inserted; its flag is cleared in the
// same WAL record. stack is the parent stack of buf's page. buf and child
// are released.
func (ix *Index) insertOnPage(buf *buffer.Buffer, off page.OffsetNumber, item []byte, stack *stackEntry, child *buffer.Buffer) error {
	p := buf.Page()
	if !fits(p, len(item)) {
		return ix.split(buf, off, item, stack, child)
	}
	// Critical section.
	if err := applyInsert(p, off, item); err != nil {
		critical(err)
	}
	bufs := []*buffer.Buffer{buf}
	var rec *wal.Record
	if child != nil {
		applyClearIncomplete(child.Page())
		bufs = append(bufs, child)
		rec = insertRecord(InfoInsertUpper, ix.rel, off, item, buf.Block(), child.Block())
	} else {
		rec = insertRecord(InfoInsertLeaf, ix.rel, off, item, buf.Block())
	}
	ix.logAndMark(rec, bufs)
	if child != nil {
		child.UnlockRelease()
	}
	buf.UnlockRelease()
	return nil
}

// planSplit chooses the split point of page p when newItem is inserted at
// newItemOff (PostgreSQL's _bt_findsplitloc, simplified): the right page
// gets the upper part of the items; the split balances the space used by
// the two halves, except that a rightmost page receiving a new last item
// is split leaving it fillFactorLeaf full (ascending inserts).
func (ix *Index) planSplit(p page.Page, blk page.BlockNumber, newItemOff page.OffsetNumber, newItem []byte) (*splitPlan, error) {
	sp := &splitPlan{
		level:      pLevel(p),
		leftBlk:    blk,
		oldRight:   pRight(p),
		newItemOff: newItemOff,
		newItem:    newItem,
	}
	items, err := sp.combinedItems(p)
	if err != nil {
		return nil, err
	}
	leaf := isLeaf(p)
	var oldHK []byte
	if !isRightmost(p) {
		oldHK = append([]byte(nil), p.Item(hikeyOff)...)
	}
	n := len(items)
	// prefix[i] = space of items[:i].
	prefix := make([]int, n+1)
	for i, it := range items {
		prefix[i+1] = prefix[i] + itemSpace(len(it))
	}
	target := 0.5
	if isRightmost(p) && int(newItemOff) == int(p.MaxOffset())+1 {
		target = fillFactorLeaf
	}
	best, bestScore := -1, 0.0
	for k := 1; k < n; k++ {
		hk := itemSpace(len(itemKey(items[k])) + pivotHeader)
		left := prefix[k] + hk
		right := prefix[n] - prefix[k]
		if !leaf {
			// items[k] becomes minus infinity on the right page.
			right += itemSpace(pivotHeader) - itemSpace(len(items[k]))
		}
		if oldHK != nil {
			right += itemSpace(len(oldHK))
		}
		if left > usableSpace || right > usableSpace {
			continue
		}
		score := float64(left)/float64(left+right) - target
		if score < 0 {
			score = -score
		}
		if best < 0 || score < bestScore {
			best, bestScore = k, score
		}
	}
	if best < 0 {
		return nil, fmt.Errorf("%w: no valid split point for %d items", ErrCorrupt, n)
	}
	sp.firstRight = best
	first := items[best]
	sp.leftHK = makePivot(first, page.InvalidBlockNumber)
	if oldHK != nil {
		sp.rightItems = append(sp.rightItems, oldHK)
	}
	if leaf {
		sp.rightItems = append(sp.rightItems, items[best:]...)
	} else {
		sp.rightItems = append(sp.rightItems, makeMinusInf(downlink(first)))
		sp.rightItems = append(sp.rightItems, items[best+1:]...)
	}
	return sp, nil
}

// Fill factors (PostgreSQL's BTREE_DEFAULT_FILLFACTOR and
// BTREE_NONLEAF_FILLFACTOR): used by Build, and by splits of the rightmost
// page when appending.
const (
	fillFactorLeaf     = 0.90
	fillFactorInternal = 0.70
)

// splitHook, if set (by tests), is called after a split has been logged
// and before the downlink is inserted into the parent; an error leaves
// the split incomplete, as a crash at that point would.
var splitHook func(level uint32) error

// split splits buf's page (exclusively locked), inserting item at off, and
// then inserts the new right page's downlink into the parent (PostgreSQL's
// _bt_split + _bt_insert_parent). child: see insertOnPage. buf and child
// are released.
func (ix *Index) split(buf *buffer.Buffer, off page.OffsetNumber, item []byte, stack *stackEntry, child *buffer.Buffer) error {
	fail := func(err error) error {
		if child != nil {
			child.UnlockRelease()
		}
		buf.UnlockRelease()
		return err
	}
	p := buf.Page()
	sp, err := ix.planSplit(p, buf.Block(), off, item)
	if err != nil {
		return fail(err)
	}
	rbuf, err := ix.pool.ExtendRel(ix.rel, smgr.MainFork)
	if err != nil {
		return fail(fmt.Errorf("btree: %w", err))
	}
	sp.rightBlk = rbuf.Block()
	var sbuf *buffer.Buffer
	if sp.oldRight != page.InvalidBlockNumber {
		// Lock order: left to right.
		if sbuf, err = ix.readLocked(sp.oldRight, buffer.LockExclusive); err != nil {
			rbuf.UnlockRelease()
			return fail(err)
		}
	}

	// Critical section.
	if err := applySplitLeft(p, sp); err != nil {
		critical(err)
	}
	if err := applySplitRight(rbuf.Page(), sp); err != nil {
		critical(err)
	}
	bufs := []*buffer.Buffer{buf, rbuf}
	if sbuf != nil {
		setLeft(sbuf.Page(), sp.rightBlk)
		bufs = append(bufs, sbuf)
	}
	childBlk := page.InvalidBlockNumber
	if child != nil {
		applyClearIncomplete(child.Page())
		bufs = append(bufs, child)
		childBlk = child.Block()
	}
	ix.logAndMark(splitRecord(ix.rel, sp, childBlk), bufs, xlog.WillInit(1))

	if sbuf != nil {
		sbuf.UnlockRelease()
	}
	if child != nil {
		child.UnlockRelease()
	}
	// The new right page is reachable only through buf's right-link until
	// its downlink exists, and buf stays locked until then.
	rbuf.UnlockRelease()
	if h := splitHook; h != nil {
		if err := h(sp.level); err != nil {
			buf.UnlockRelease()
			return err
		}
	}
	return ix.insertParent(buf, stack)
}

// finishSplit completes the incomplete split of buf's page (exclusively
// locked) by inserting the downlink of its right sibling into the parent
// (PostgreSQL's _bt_finish_split). stack is the parent stack of buf's
// level. buf is released.
func (ix *Index) finishSplit(buf *buffer.Buffer, stack *stackEntry) error {
	if !isIncomplete(buf.Page()) || isRightmost(buf.Page()) {
		buf.UnlockRelease()
		return fmt.Errorf("%w: block %d: bad incomplete split", ErrCorrupt, buf.Block())
	}
	return ix.insertParent(buf, stack)
}

// insertParent inserts the downlink of the right sibling of buf's page
// (exclusively locked, flagged INCOMPLETE_SPLIT; its high key is the
// separator) into the parent level, creating a new root if buf's page is
// the root. buf is released.
func (ix *Index) insertParent(buf *buffer.Buffer, stack *stackEntry) error {
	p := buf.Page()
	right := pRight(p)
	item := makePivot(p.Item(hikeyOff), right)
	root, _, err := ix.getRoot()
	if err != nil {
		buf.UnlockRelease()
		return err
	}
	// The root only changes in newRoot, under the old root's lock.
	if root == buf.Block() {
		return ix.newRoot(buf, item)
	}
	pbuf, off, err := ix.findParent(stack, buf.Block(), pLevel(p)+1)
	if err != nil {
		buf.UnlockRelease()
		return err
	}
	var pstack *stackEntry
	if stack != nil {
		pstack = stack.parent
	}
	return ix.insertOnPage(pbuf, off+1, item, pstack, buf)
}

// findParent returns the page at level holding the downlink to child,
// exclusively locked, and the downlink's offset (PostgreSQL's
// _bt_getstackbuf). It starts at the page recorded in stack (or, without a
// stack, at the leftmost page of the level) and moves right; incomplete
// splits on the way are finished.
func (ix *Index) findParent(stack *stackEntry, child page.BlockNumber, level uint32) (*buffer.Buffer, page.OffsetNumber, error) {
	var blk page.BlockNumber
	var hint page.OffsetNumber
	var pstack *stackEntry
	if stack != nil {
		blk, hint, pstack = stack.blk, stack.off, stack.parent
	} else {
		var err error
		if blk, err = ix.leftmostAt(level); err != nil {
			return nil, 0, err
		}
	}
	for {
		buf, err := ix.readLocked(blk, buffer.LockExclusive)
		if err != nil {
			return nil, 0, err
		}
		p := buf.Page()
		if pLevel(p) != level {
			buf.UnlockRelease()
			return nil, 0, fmt.Errorf("%w: block %d has level %d, expected %d", ErrCorrupt, blk, pLevel(p), level)
		}
		if isIncomplete(p) {
			if err := ix.finishSplit(buf, pstack); err != nil {
				return nil, 0, err
			}
			continue
		}
		fd, max := firstData(p), p.MaxOffset()
		if hint >= fd && hint <= max && downlink(p.Item(hint)) == child {
			return buf, hint, nil
		}
		for o := fd; o <= max; o++ {
			if downlink(p.Item(o)) == child {
				return buf, o, nil
			}
		}
		if isRightmost(p) {
			buf.UnlockRelease()
			return nil, 0, fmt.Errorf("%w: no downlink to block %d at level %d", ErrCorrupt, child, level)
		}
		blk, hint = pRight(p), 0
		buf.UnlockRelease()
	}
}

// leftmostAt returns the leftmost page of the given level.
func (ix *Index) leftmostAt(level uint32) (page.BlockNumber, error) {
	blk, rootLevel, err := ix.getRoot()
	if err != nil {
		return 0, err
	}
	if rootLevel < level {
		return 0, fmt.Errorf("%w: level %d above root level %d", ErrCorrupt, level, rootLevel)
	}
	for {
		buf, err := ix.readLocked(blk, buffer.LockShared)
		if err != nil {
			return 0, err
		}
		p := buf.Page()
		// A stale root may have left siblings; levels never have pages
		// to the left of the root's leftmost descendant, though, since
		// splits only add pages to the right.
		lvl := pLevel(p)
		if lvl == level {
			buf.UnlockRelease()
			return blk, nil
		}
		if lvl < level || isLeaf(p) {
			buf.UnlockRelease()
			return 0, fmt.Errorf("%w: level %d not found", ErrCorrupt, level)
		}
		blk = downlink(p.Item(firstData(p)))
		buf.UnlockRelease()
	}
}

// newRoot creates a new root above the old root buf (exclusively locked,
// just split; item is the downlink to its right sibling) and points the
// metapage to it (PostgreSQL's _bt_newroot). buf is released.
func (ix *Index) newRoot(buf *buffer.Buffer, item []byte) error {
	rootBuf, err := ix.pool.ExtendRel(ix.rel, smgr.MainFork)
	if err != nil {
		buf.UnlockRelease()
		return fmt.Errorf("btree: %w", err)
	}
	meta, err := ix.read(MetaBlock)
	if err != nil {
		rootBuf.UnlockRelease()
		buf.UnlockRelease()
		return err
	}
	meta.Lock(buffer.LockExclusive)
	level := pLevel(buf.Page()) + 1
	items := [][]byte{makeMinusInf(buf.Block()), item}

	// Critical section.
	if err := applyNewRoot(rootBuf.Page(), level, items); err != nil {
		critical(err)
	}
	applyClearIncomplete(buf.Page())
	setMetaRoot(meta.Page(), rootBuf.Block(), level)
	bufs := []*buffer.Buffer{rootBuf, buf, meta}
	ix.logAndMark(newRootRecord(ix.rel, rootBuf.Block(), buf.Block(), level, items), bufs, xlog.WillInit(0))
	meta.UnlockRelease()
	rootBuf.UnlockRelease()
	buf.UnlockRelease()
	return nil
}
