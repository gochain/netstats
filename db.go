package netstats

import (
	"context"
	"fmt"
	"math/rand"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"
)

type DB struct {
	networkName string
	lgr         *zap.Logger

	mu    sync.RWMutex
	nodes map[string]*Node // by ID

	blocks       map[string]*Block         // blocks by hash
	propagations map[string][]*Propagation // propagations by hash

	bestBlockNumberNotify chan struct{} // notify clients of new best block#

	chart       *Chart        // cached chart data
	chartNotify chan struct{} // notify clients of new chart

	// Set of data for trusted IPs. Must be set before using DB.
	Trusted TrustedByIP
	// If true, only allow trusted IPs.
	Strict bool

	// Geolocation service used for IPs not in TrustedByIP.
	GeoService GeoService

	// Now returns the current time, in milliseconds.
	Now func() int64
}

func NewDB(networkName string, lgr *zap.Logger) *DB {
	db := &DB{
		networkName:  networkName,
		lgr:          lgr,
		nodes:        make(map[string]*Node),
		blocks:       make(map[string]*Block),
		propagations: make(map[string][]*Propagation),

		bestBlockNumberNotify: make(chan struct{}),

		chartNotify: make(chan struct{}),

		Trusted:    make(TrustedByIP),
		GeoService: &NopGeoService{},

		Now: func() int64 { return int64(time.Now().UnixNano() / int64(time.Millisecond)) },
	}
	db.chart = db.bestBlockchain().Chart()
	return db
}

// BestBlockNumberNotify returns a channel that closes when a new best block number increases.
func (db *DB) BestBlockNumberNotify() <-chan struct{} {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.bestBlockNumberNotify
}

// notifyBestBlockNumber closes the current notify channel and creates a new one.
func (db *DB) notifyBestBlockNumber() {
	close(db.bestBlockNumberNotify)
	db.bestBlockNumberNotify = make(chan struct{})
}

// Chart returns the last cached chart data.
func (db *DB) Chart() *Chart {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.chart
}

// ChartNotify returns a channel that closes when new charts are available.
func (db *DB) ChartNotify() <-chan struct{} {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.chartNotify
}

// notifyChart closes the current notify channel and creates a new one.
func (db *DB) notifyChart() {
	db.chart = db.bestBlockchain().Chart()
	close(db.chartNotify)
	db.chartNotify = make(chan struct{})
}

// FindNodeByID returns a node by node ID.
// Returns ErrNodeNotFound if node does not exist.
func (db *DB) FindNodeByID(ctx context.Context, id string) (*Node, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	node := db.nodes[id]
	if node == nil {
		return nil, ErrNodeNotFound
	}
	return node.Clone(), nil
}

// Nodes returns a list of all nodes, sorted by id.
func (db *DB) Nodes(ctx context.Context) ([]*Node, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	a := make([]*Node, 0, len(db.nodes))
	for _, node := range db.nodes {
		a = append(a, node.Clone())
	}
	sort.Slice(a, func(i, j int) bool { return a[i].ID < a[j].ID })
	return a, nil
}

// Blocks returns a list of all blocks.
func (db *DB) Blocks(ctx context.Context) ([]*Block, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	a := make([]*Block, 0, len(db.blocks))
	for _, block := range db.blocks {
		a = append(a, block.Clone())
	}
	sort.Slice(a, func(i, j int) bool { return CompareBlocks(a[i], a[j]) == -1 })
	return a, nil
}

// CreateNodeIfNotExists adds the node to the database if it is not already registered.
// Returns the node's ID, which may be updated if the node is trusted.
func (db *DB) CreateNodeIfNotExists(ctx context.Context, node *Node) (string, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	// Update geolocation.
	node = node.Clone()
	if node.Geo == nil {
		node.Geo = &Geo{}
	}
	if node.Info != nil && node.Info.IP != "" {
		if trusted := db.Trusted[node.Info.IP]; trusted != nil {
			node.Trusted = true
			node.Geo = trusted.Geo.Clone()
			if trusted.ID != "" {
				node.ID = trusted.ID
				node.Info.Name = trusted.ID
			} else if node.ID == "" {
				return "", fmt.Errorf("unamed node: %s", node.Info.IP)
			}
			db.lgr.Info("Added trusted node", zap.String("ip", node.Info.IP), zap.String("id", node.ID), zap.Object("geo", node.Geo))
		} else if db.Strict {
			return "", fmt.Errorf("untrusted IP: %s", node.Info.IP)
		} else {
			// Untrusted, but we're not in strict mode.
			if node.ID == "" {
				return "", fmt.Errorf("unamed node: %s", node.Info.IP)
			}
			if geo, err := db.GeoService.GeoByIP(context.Background(), node.Info.IP); err != nil {
				db.lgr.Info("Added unknown node, but failed to find geolocation", zap.String("ip", node.Info.IP), zap.String("id", node.ID))
			} else if geo != nil {
				node.Geo = geo.Clone()
				db.lgr.Info("Added unknown node", zap.String("ip", node.Info.IP), zap.String("id", node.ID), zap.Object("geo", node.Geo))
			}
		}
	} else if db.Strict {
		return "", fmt.Errorf("unknown node: %#v", node.Info)
	}

	// If node already exists, simply mark it as active.
	if n := db.nodes[node.ID]; n != nil {
		n.Info = node.Info
		n.setState(true, db.Now())
		return node.ID, nil
	}

	// Otherwise initialize.
	if node.Info == nil {
		node.Info = &NodeInfo{}
	}
	if node.Stats == nil {
		node.Stats = &Stats{}
	}
	if node.Uptime == nil {
		node.Uptime = &Uptime{}
	}
	db.nodes[node.ID] = node

	// Mark node as active.
	node.setState(true, db.Now())

	return node.ID, nil
}

// UpdatePending updates the pending stat for a given node.
func (db *DB) UpdatePending(ctx context.Context, nodeID string, pending int) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	node := db.nodes[nodeID]
	if node == nil {
		return ErrNodeNotFound
	}
	node.Stats.Pending = pending

	return nil
}

// UpdateStats updates basic stats for a given node.
func (db *DB) UpdateStats(ctx context.Context, nodeID string, stats Stats) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	node := db.nodes[nodeID]
	if node == nil {
		return ErrNodeNotFound
	}

	node.Stats.Active = stats.Active
	node.Stats.Mining = stats.Mining
	node.Stats.Syncing = stats.Syncing
	node.Stats.Hashrate = stats.Hashrate
	node.Stats.Peers = stats.Peers
	node.Stats.GasPrice = stats.GasPrice
	node.Stats.Uptime = stats.Uptime

	return nil
}

// AddBlock adds a block to the database on behalf of a node. Updates the
// propagation stats for the block & node based on the current time.
func (db *DB) AddBlock(ctx context.Context, nodeID string, block *Block) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	node := db.nodes[nodeID]
	if node == nil {
		return ErrNodeNotFound
	} else if block == nil {
		return ErrBlockRequired
	}

	now := db.Now()
	block.Arrived, block.Received = now, now
	block.Trusted = node.Trusted

	bestBlockNumber := db.bestBlockNumber()

	blockAdded := db.addBlock(ctx, block)
	propAdded := db.addBlockPropagation(ctx, block.Hash, nodeID, now)
	if !blockAdded && !propAdded {
		return nil
	}
	db.trim()

	// If there is a higher block number then notify clients.
	if db.bestBlockNumber() > bestBlockNumber {
		db.notifyBestBlockNumber()
	}

	if bc := db.bestBlockchain(); bc != nil && bc.Len() > 0 {
		history := bc.NodePropagation(nodeID)
		if node.Stats.Block == nil || block.Number != node.Stats.Block.Number || block.Hash != node.Stats.Block.Hash {
			node.Stats.Block = block.Clone()
			node.Stats.Block.Propagation = history[len(history)-1]
		}
		node.setHistory(history)
	}

	db.notifyChart()

	return nil
}

// AddBlocks adds one or more blocks on behalf of a node.
func (db *DB) AddBlocks(ctx context.Context, nodeID string, blocks []*Block) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	node := db.nodes[nodeID]
	if node == nil {
		return ErrNodeNotFound
	}

	bestBlockNumber := db.bestBlockNumber()

	now := db.Now()
	var changed bool
	for _, block := range blocks {
		if block == nil {
			continue
		}
		block.Trusted = node.Trusted
		block.Arrived, block.Received = now, now

		if db.addBlock(ctx, block) {
			changed = true
		}
		if db.addBlockPropagation(ctx, block.Hash, nodeID, now) {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	db.trim()

	// If there is a higher block number then notify clients.
	if db.bestBlockNumber() > bestBlockNumber {
		db.notifyBestBlockNumber()
	}

	db.notifyChart()

	return nil
}

// UpdateLatency sets the latency stat for a given node.
func (db *DB) UpdateLatency(ctx context.Context, id string, latency int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	node := db.nodes[id]
	if node == nil {
		return ErrNodeNotFound
	}
	node.Stats.Latency = latency
	return nil
}

// SetInactive marks a given node as inactive.
func (db *DB) SetInactive(ctx context.Context, id string) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	node := db.nodes[id]
	if node == nil {
		return ErrNodeNotFound
	}
	node.setState(false, db.Now())
	return nil
}

// BestBlockNumber returns the block number of the best block.
func (db *DB) BestBlockNumber(ctx context.Context) int {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.bestBlockNumber()
}

// MaxBlockNumber returns the block number of the highest block.
func (db *DB) MaxBlockNumber(ctx context.Context) int {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.maxBlockNumber()
}

// MinBlockNumber returns the block number of the lowest block.
func (db *DB) MinBlockNumber(ctx context.Context) int {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.minBlockNumber()
}

// MissingBlockNumbers returns block numbers in [max-MaxHistory, max] in descending
// order that are not currently stored in db.blocks.
func (db *DB) MissingBlockNumbers(ctx context.Context) []int {
	db.mu.RLock()
	defer db.mu.RUnlock()

	maxBlock := db.maxBlockNumber()
	if maxBlock <= 0 {
		return nil
	}
	minBlock := maxBlock - MaxHistory
	if minBlock < 0 {
		minBlock = 0
	}

	present := make(map[int]struct{}, len(db.blocks))
	for _, b := range db.blocks {
		present[b.Number] = struct{}{}
	}

	var missing []int
	for n := maxBlock; n >= minBlock; n-- {
		if _, ok := present[n]; !ok {
			missing = append(missing, n)
		}
	}
	return missing
}

// addBlock adds the block to the database if it hasn't been added yet.
// Returns true if the block was newly inserted.
func (db *DB) addBlock(ctx context.Context, block *Block) bool {
	if _, ok := db.blocks[block.Hash]; ok {
		return false
	}

	// Clone block and initialize fields.
	block = block.Clone()
	block.Propagation = 0
	block.Time = 0

	// Calculate time based on parent block arrival time.
	if parent := db.blocks[block.ParentHash]; parent != nil {
		block.Time = block.Arrived - parent.Arrived
	}

	db.blocks[block.Hash] = block
	return true
}

// addBlockPropagation adds node propagation information for a given block.
// Returns true if a new propagation entry was recorded.
func (db *DB) addBlockPropagation(ctx context.Context, hash, nodeID string, received int64) bool {
	// Exit if node propagation already exists.
	propagations := db.propagations[hash]
	for i := range propagations {
		if propagations[i].NodeID == nodeID {
			return false
		}
	}

	// Determine first received time for this block.
	initial := received
	if len(propagations) > 0 {
		initial = propagations[0].Received
	}

	// Save propagation time for node & sort by received time.
	propagations = append(propagations, &Propagation{
		NodeID:      nodeID,
		Received:    received,
		Propagation: received - initial,
	})
	sort.Slice(propagations, func(i, j int) bool { return propagations[i].Received < propagations[j].Received })

	// Update propagation list.
	db.propagations[hash] = propagations
	return true
}

func (db *DB) bestBlockchain() *Blockchain {
	bc := NewBlockchain()
	bc.networkName = db.networkName
	for block := db.bestBlock(); block != nil && bc.Len() <= MaxHistory; block = db.blocks[block.ParentHash] {
		bc.blocks = append(bc.blocks, block)
		bc.propagations = append(bc.propagations, db.propagations[block.Hash])
	}
	for i, j := 0, len(bc.blocks)-1; i < j; i, j = i+1, j-1 {
		bc.blocks[i], bc.blocks[j] = bc.blocks[j], bc.blocks[i]
		bc.propagations[i], bc.propagations[j] = bc.propagations[j], bc.propagations[i]
	}
	bc.Trim(MaxHistory)
	return bc
}

func (db *DB) bestBlock() *Block {
	var best *Block
	for _, block := range db.blocks {
		if best == nil {
			best = block
			continue
		}
		if cmp := CompareBlocks(best, block); cmp == -1 || (cmp == 0 && rand.Intn(2) == 0) {
			best = block
			continue
		}
	}
	return best
}

func (db *DB) bestBlockNumber() int {
	block := db.bestBlock()
	if block == nil {
		return 0
	}
	return block.Number
}

func (db *DB) maxBlockNumber() int {
	var max int
	for _, block := range db.blocks {
		if block.Number > max {
			max = block.Number
		}
	}
	return max
}

func (db *DB) minBlockNumber() int {
	var min int
	for _, block := range db.blocks {
		if min == 0 || block.Number < min {
			min = block.Number
		}
	}
	return min
}

// trim removes all blocks below a given threshold from the highest block.
func (db *DB) trim() {
	minBlockNumber := db.bestBlockNumber() - MaxHistory
	for _, block := range db.blocks {
		if block.Number < minBlockNumber {
			delete(db.blocks, block.Hash)
			delete(db.propagations, block.Hash)
		}
	}
}

// RemoveOldNodes removes nodes that aren't active and haven't been updated recently.
func (db *DB) RemoveOldNodes() {
	db.mu.Lock()
	defer db.mu.Unlock()

	for key, node := range db.nodes {
		if !node.Uptime.LastStatus && db.Now()-node.Uptime.LastUpdate > MaxInactiveTime {
			delete(db.nodes, key)
		}
	}
}
