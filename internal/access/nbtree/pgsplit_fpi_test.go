package nbtree

import (
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestSplitBareBlocksCarryFirstTouchImage pins which pages of a split need an
// image. Redo rebuilds only the right half from the record; the left half (a
// change of the page), the old right sibling and the incomplete-split child
// (bare references) are re-derived from the page it finds, which a crash may
// have torn. So on their first change after a checkpoint the split record
// itself must carry their images — a separate record after it comes too late.
//
// The test publishes a redo pointer above every page's watermark (so every page
// owes a fresh image), then drives one split of a NON-rightmost leaf.
func TestSplitBareBlocksCarryFirstTouchImage(t *testing.T) {
	dir := t.TempDir()
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir})
	defer mgr.Close()

	var mu sync.Mutex
	nextLSN := storage.LSN(1 << 20) // comfortably above the published redo
	var fpiBlocks []storage.BlockNumber
	var recording bool

	logFPI := func(_ storage.RelFileNode, blk storage.BlockNumber, _ storage.Page) (storage.LSN, error) {
		mu.Lock()
		defer mu.Unlock()
		nextLSN += 8
		if recording {
			fpiBlocks = append(fpiBlocks, blk)
		}
		return nextLSN, nil
	}

	type splitCall struct {
		left, right, sib storage.BlockNumber
		leftImage        bool
		rightImage       bool
		sibImage         bool
	}
	var splits []splitCall
	logSplit := func(_ storage.RelFileNode, leftBlk, rightBlk storage.BlockNumber, prePage, leftPage, rightPage storage.Page, newItem []byte, sibBlk storage.BlockNumber, _ storage.Page, _ storage.BlockNumber, images ...storage.Page) (storage.LSN, error) {
		mu.Lock()
		defer mu.Unlock()
		nextLSN += 8
		if recording {
			splits = append(splits, splitCall{leftBlk, rightBlk, sibBlk, images[0] != nil, images[1] != nil, images[2] != nil})
		}
		return nextLSN, nil
	}

	pool, err := storage.NewPool(mgr, storage.PoolConfig{
		Slots:          64,
		LogPageImage:   logFPI,
		FullPageWrites: true,
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()
	rel := storage.RelFileNode{DBOid: 1, RelOid: 9311, Fork: storage.MainFork}

	bt, err := CreateWithOptions(pool, rel, Options{LogSplit: logSplit})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Ascending even keys build a multi-leaf tree; every split here is of the
	// rightmost leaf, so none of them carries a sibling block.
	for i := 0; i < 3000; i++ {
		ptr := storage.ItemPointer{Block: storage.BlockNumber(i + 1), Offset: 1}
		if err := bt.Insert(EncodeInt4(int32(i*2)), ptr); err != nil {
			t.Fatalf("seed Insert(%d): %v", i*2, err)
		}
	}

	// Every page's watermark is now below the published redo: the next mutation
	// of each owes a first-touch image, exactly as after a checkpoint.
	mu.Lock()
	pool.PublishRedoRecPtr(uint64(nextLSN))
	recording = true
	mu.Unlock()

	// Odd keys land in the interior leaves, so these splits DO relink an old
	// right sibling.
	for i := 0; i < 3000 && len(splits) == 0; i++ {
		// A checkpoint before every insert: the one that splits is then the
		// first change of all its pages, not only of the sibling.
		mu.Lock()
		pool.PublishRedoRecPtr(uint64(nextLSN))
		fpiBlocks = nil
		mu.Unlock()
		ptr := storage.ItemPointer{Block: storage.BlockNumber(i + 1), Offset: 2}
		if err := bt.Insert(EncodeInt4(int32(i*2+1)), ptr); err != nil {
			t.Fatalf("Insert(%d): %v", i*2+1, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(splits) == 0 {
		t.Fatal("no split observed after the redo publication")
	}
	sc := splits[0]
	if sc.sib == storage.InvalidBlockNumber {
		t.Fatalf("first observed split (left=%d right=%d) was rightmost; the test needs an interior split", sc.left, sc.right)
	}
	if !sc.sibImage || !sc.leftImage {
		t.Errorf("image of the sibling %v, of the left half %v; the split record must carry both", sc.sibImage, sc.leftImage)
	}
	if sc.rightImage {
		t.Error("the right half, which redo rebuilds, has an image too")
	}
	for _, blk := range fpiBlocks {
		if blk == sc.left || blk == sc.right || blk == sc.sib {
			t.Errorf("block %d has a separate image record", blk)
		}
	}
}
