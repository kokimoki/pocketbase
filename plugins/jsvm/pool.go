package jsvm

import (
	"sync"
	"time"

	"github.com/dop251/goja"
)

type poolItem struct {
	mux      sync.Mutex
	busy     bool
	vm       *goja.Runtime
	lastUsed time.Time // kokimoki: 497
}

type vmsPool struct {
	mux         sync.RWMutex
	factory     func() *goja.Runtime
	items       []*poolItem
	baseSize    int           // kokimoki: 497
	maxSize     int           // kokimoki: 497
	idleTimeout time.Duration // kokimoki: 497
	now         func() time.Time
}

// newPool creates a new pool with pre-warmed vms generated from the specified factory.
func newPool(size int, factory func() *goja.Runtime) *vmsPool {
	return newPoolConfig(size, 0, 0, factory)
}

// kokimoki: 497
// newPoolConfig creates a pool that may grow from size up to maxSize items.
// If maxSize <= size it behaves exactly like the upstream fixed-size pool.
func newPoolConfig(size, maxSize int, idleTimeout time.Duration, factory func() *goja.Runtime) *vmsPool {
	if size < 0 {
		size = 0
	}
	if maxSize <= size {
		maxSize = size
	}
	if maxSize > size && idleTimeout <= 0 {
		idleTimeout = 60 * time.Second
	}

	pool := &vmsPool{
		factory:     factory,
		items:       make([]*poolItem, size),
		baseSize:    size,
		maxSize:     maxSize,
		idleTimeout: idleTimeout,
		now:         time.Now,
	}

	for i := 0; i < size; i++ {
		vm := pool.factory()
		pool.items[i] = &poolItem{vm: vm}
	}

	return pool
}

// run executes "call" with a vm created from the pool
// (either from the buffer or a new one if all buffered vms are busy)
func (p *vmsPool) run(call func(vm *goja.Runtime) error) error {
	item, needPrune := p.acquire()
	if needPrune && item != nil {
		p.prune()
	}

	// create a new one-off item if all of the pool items are currently busy
	if item == nil {
		if p.maxSize <= p.baseSize {
			return call(p.factory())
		}

		item = p.acquireOrGrow()
		if item == nil {
			return call(p.factory())
		}
	}

	execErr := call(item.vm)

	// "free" the vm
	item.mux.Lock()
	item.busy = false
	if p.maxSize > p.baseSize {
		item.lastUsed = p.now()
	}
	item.mux.Unlock()

	return execErr
}

// kokimoki: 497
// acquire tries to find a free pooled vm without taking the pool write lock.
// It also reports whether an extra vm has exceeded its idle timeout.
func (p *vmsPool) acquire() (*poolItem, bool) {
	p.mux.RLock()
	defer p.mux.RUnlock()

	checkPrune := p.maxSize > p.baseSize && len(p.items) > p.baseSize
	var now time.Time
	if checkPrune {
		now = p.now()
	}

	var freeItem *poolItem
	needPrune := false
	for i, item := range p.items {
		item.mux.Lock()
		if item.busy {
			item.mux.Unlock()
			continue
		}
		if checkPrune && i >= p.baseSize && now.Sub(item.lastUsed) >= p.idleTimeout {
			needPrune = true
			item.mux.Unlock()
			continue
		}
		if freeItem == nil {
			item.busy = true
			item.mux.Unlock()
			freeItem = item
			if !checkPrune {
				break
			}
			continue
		}
		item.mux.Unlock()
	}

	return freeItem, needPrune
}

// kokimoki: 497
// acquireOrGrow prunes expired extras, rechecks for a free item and grows the
// pool if it is below maxSize.
func (p *vmsPool) acquireOrGrow() *poolItem {
	p.mux.Lock()
	defer p.mux.Unlock()

	p.pruneLocked()

	for _, item := range p.items {
		item.mux.Lock()
		if item.busy {
			item.mux.Unlock()
			continue
		}
		item.busy = true
		item.mux.Unlock()
		return item
	}

	if len(p.items) >= p.maxSize {
		return nil
	}

	vm := p.factory()
	item := &poolItem{vm: vm, busy: true, lastUsed: p.now()}
	p.items = append(p.items, item)
	return item
}

// kokimoki: 497
// prune lazily drops idle extra vms.
func (p *vmsPool) prune() {
	p.mux.Lock()
	defer p.mux.Unlock()

	p.pruneLocked()
}

// kokimoki: 497
// pruneLocked drops extra vms that have not been used for idleTimeout.
// The first baseSize vms are never dropped.
func (p *vmsPool) pruneLocked() {
	if len(p.items) <= p.baseSize {
		return
	}

	now := p.now()
	oldLen := len(p.items)
	kept := p.items[:p.baseSize]
	for i := p.baseSize; i < oldLen; i++ {
		item := p.items[i]
		item.mux.Lock()
		expired := !item.busy && now.Sub(item.lastUsed) >= p.idleTimeout
		item.mux.Unlock()
		if !expired {
			kept = append(kept, item)
		}
	}
	for i := len(kept); i < oldLen; i++ {
		p.items[i] = nil
	}
	p.items = kept
}
