package backend

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	// diskInterval is how often the free disk space of a backend is read.
	diskInterval = 30 * time.Second
	// diskLimit is how long one reading may take.
	diskLimit = 5 * time.Second
	// gib is the unit of min_free_disk_gb.
	gib = 1 << 30
)

// diskReader is a backend that can tell how much space is free on the disk of its
// instances.
type diskReader interface {
	// FreeDisk returns the free bytes, and the directory that it looked at.
	FreeDisk(ctx context.Context) (free uint64, dir string, err error)
}

// disk is the free space of a backend that has min_free_disk_gb.
type disk struct {
	reader  diskReader
	min     uint64 // Bytes
	reading chan struct{}

	mu      sync.Mutex // Protects the fields below
	low     bool
	unknown bool
}

// ReadDisks reads the free disk space of the backends that have min_free_disk_gb
// once, and returns when each reading has returned or reached its limit.
func (c *Coordinator) ReadDisks(ctx context.Context) {
	var wg sync.WaitGroup
	for name, d := range c.disks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.readDisk(ctx, name, d)
		}()
	}
	wg.Wait()
}

// WatchDisks reads the free disk space of the backends that have min_free_disk_gb
// every diskInterval, each on its own, until ctx ends.
func (c *Coordinator) WatchDisks(ctx context.Context) {
	var wg sync.WaitGroup
	for name, d := range c.disks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(c.diskInterval):
				}
				c.readDisk(ctx, name, d)
			}
		}()
	}
	wg.Wait()
}

// LowOnDisk reports whether a backend had less free disk space than its
// min_free_disk_gb at the last reading. It is false if that reading failed.
func (c *Coordinator) LowOnDisk(name string) bool {
	d := c.disks[name]
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.low
}

// readDisk makes one reading. A reading that reaches its limit counts as unknown, and
// the next one does not start while it has not returned, since the file system may
// not answer at all.
func (c *Coordinator) readDisk(ctx context.Context, name string, d *disk) {
	select {
	case d.reading <- struct{}{}:
	default:
		c.unknownDisk(name, d, errors.New("the last reading has not returned yet"))
		return
	}

	type result struct {
		free uint64
		dir  string
		err  error
	}
	done := make(chan result, 1)
	limited, cancel := context.WithTimeout(ctx, c.diskLimit)
	defer cancel()
	go func() {
		defer func() { <-d.reading }()
		free, dir, err := d.reader.FreeDisk(limited)
		done <- result{free, dir, err}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			c.unknownDisk(name, d, r.err)
			return
		}
		c.knownDisk(name, d, r.free, r.dir)
	case <-limited.Done():
		if ctx.Err() == nil {
			c.unknownDisk(name, d, fmt.Errorf("took longer than %s", c.diskLimit))
		}
	}
}

// knownDisk records a reading, and logs when the backend becomes low or has enough
// again.
func (c *Coordinator) knownDisk(name string, d *disk, free uint64, dir string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	wasLow, low := d.low, free < d.min
	d.low, d.unknown = low, false
	switch {
	case low && !wasLow:
		c.log.Warn().Str("backend", name).Str("directory", dir).
			Str("free", gigabytes(free)).Uint64("min_free_disk_gb", d.min/gib).
			Msg("Backend has less free disk space than min_free_disk_gb, creating no runners on it")
	case !low && wasLow:
		c.log.Info().Str("backend", name).Str("directory", dir).
			Str("free", gigabytes(free)).Uint64("min_free_disk_gb", d.min/gib).
			Msg("Backend has enough free disk space again")
	}
}

// unknownDisk records a reading that failed. The backend is then used as if it had
// enough space, so that a broken check does not stop all jobs. Only the first failure
// in a row is logged.
func (c *Coordinator) unknownDisk(name string, d *disk, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.unknown {
		c.log.Warn().Err(err).Str("backend", name).
			Msg("Failed to read the free disk space of a backend, creating runners as if there were enough")
	}
	d.low, d.unknown = false, true
}

// gigabytes formats bytes in GB of 1024 MB, like min_free_disk_gb.
func gigabytes(n uint64) string {
	return fmt.Sprintf("%.1f GB", float64(n)/gib)
}
