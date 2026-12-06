package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jsnjack/mailbox/internal/activity"
	"github.com/jsnjack/mailbox/internal/backend"
	"github.com/jsnjack/mailbox/internal/config"
	"github.com/jsnjack/mailbox/internal/logging"
	"github.com/jsnjack/mailbox/internal/model"
	"github.com/jsnjack/mailbox/internal/store"
)

// ErrHistoryExpired means the stored historyId is older than Gmail's retention
// window; the caller should run a full backfill to recover.
var ErrHistoryExpired = errors.New("gmail historyId expired; full resync required")

// backfillWorkers bounds how many message fetches run concurrently from the
// engine. The Gmail client additionally caps in-flight requests and quota use,
// so this only needs to keep the pipeline full.
const backfillWorkers = 20

// backfillBatch is how many fetched messages are committed per transaction
// during backfill and search hydration — large enough to amortize commit/fsync
// overhead, small enough to keep memory and lock-hold time bounded.
const backfillBatch = 200

// Engine runs sync operations against the store and publishes changes.
type Engine struct {
	Store *store.Store
	Hub   *Hub

	// Manual and background sync must not overwrite each other's checkpoints.
	syncMuMu sync.Mutex
	syncMus  map[int64]*sync.Mutex

	// sweepMus serializes SweepOutbox per account so overlapping sweeps (the
	// background timer, the user's "Send now", and per-item "retry" all trigger
	// one) can't both claim and send the same queued item — which would deliver
	// the message to the recipient twice. Per account, not engine-wide: one
	// account's slow send (bounded, but SMTP DATA allows minutes) must not
	// delay every other account's outbox. sweepMuMu guards the map.
	sweepMuMu sync.Mutex
	sweepMus  map[int64]*sync.Mutex

	// mirror holds a per-account FIFO queue (drained by one goroutine each) that
	// serializes provider label-mirror operations in submission order, so an
	// action and its Undo can't reach the provider out of order. See mirrorAsync.
	// mirrorDone carries the matching drain goroutine's exit signal, so
	// StopAccount can hand callers something to wait on before they tear down
	// the backend the queued closures captured.
	mirrorMu   sync.Mutex
	mirror     map[int64]chan func()
	mirrorDone map[int64]chan struct{}

	// Now returns the current time; overridable in tests to drive the outbox
	// not_before undo-window logic deterministically. nil means time.Now.
	Now func() time.Time

	// fetchFails counts, per account and message id, how many consecutive
	// incremental passes failed to fetch that message's metadata. Incremental
	// holds the sync cursor on a transient fetch failure so the next pass
	// retries unfinished checkpoint IDs — but one permanently unfetchable
	// message would then pin the cursor forever. After
	// maxFetchFailPasses the id stops holding the cursor (fetches are still
	// attempted; a later success clears the count, and a skipped message
	// remains recoverable by Resync). In-memory: a restart just retries.
	fetchFailMu sync.Mutex
	fetchFails  map[int64]map[string]int

	bodyFetchMu sync.Mutex
	bodyFetches map[bodyFetchKey]*bodyFetch

	// syncedAt records each account's last completed sync pass in this process,
	// so a pass after a long gap (launch, a suspended laptop, an outage) knows to
	// bring the inbox up to date before it reads the whole change log.
	syncedMu sync.Mutex
	syncedAt map[int64]time.Time
	// inboxDone remembers each account's last inbox refresh, so a Resync that
	// follows an Incremental which just found the cursor expired neither lists
	// the inbox again nor re-downloads the messages it fetched.
	inboxDone map[int64]inboxRefresh
}

type inboxRefresh struct {
	at      time.Time
	fetched []string
}

// maxFetchFailPasses is how many consecutive failed passes a message may hold
// the sync cursor before it is skipped (see fetchFails).
const maxFetchFailPasses = 3

// noteFetchFailures bumps the failure count of each failed id and reports
// whether the cursor should still be held: true while any id is under
// maxFetchFailPasses. Ids crossing the threshold are logged loudly.
func (e *Engine) noteFetchFailures(accountID int64, failedIDs []string) (holdCursor bool) {
	e.fetchFailMu.Lock()
	defer e.fetchFailMu.Unlock()
	if e.fetchFails == nil {
		e.fetchFails = map[int64]map[string]int{}
	}
	m := e.fetchFails[accountID]
	if m == nil {
		m = map[string]int{}
		e.fetchFails[accountID] = m
	}
	for _, id := range failedIDs {
		m[id]++
		switch {
		case m[id] == maxFetchFailPasses:
			slog.Default().Warn("incremental: message failed too many passes; no longer holding cursor for it",
				"account", accountID, "id", id, "passes", m[id])
		case m[id] < maxFetchFailPasses:
			holdCursor = true
		}
	}
	return holdCursor
}

// clearFetchFailures resets the failure counts of ids that fetched successfully.
func (e *Engine) clearFetchFailures(accountID int64, fetchedIDs []string) {
	e.fetchFailMu.Lock()
	defer e.fetchFailMu.Unlock()
	m := e.fetchFails[accountID]
	if m == nil {
		return
	}
	for _, id := range fetchedIDs {
		delete(m, id)
	}
}

// now returns the engine's clock (time.Now unless overridden for tests).
func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// NewEngine returns an engine writing to st and publishing to hub (hub may be nil).
func NewEngine(st *store.Store, hub *Hub) *Engine {
	return &Engine{Store: st, Hub: hub}
}

func (e *Engine) publish(c Change) {
	if e.Hub != nil {
		e.Hub.Publish(c)
	}
}

// NotifyAuthExpired publishes an AuthExpired change so the UI can tell the user
// to reconnect the account. Used when a sync fails because the refresh token was
// revoked or expired — a state that cannot be recovered without re-login.
func (e *Engine) NotifyAuthExpired(accountID int64) {
	logging.Trace("syncer: auth expired", "account", accountID)
	e.publish(Change{Kind: AuthExpired, AccountID: accountID})
}

// SyncLabels refreshes the account's label set from Gmail.
func (e *Engine) SyncLabels(ctx context.Context, b backend.Backend, accountID int64) (int, error) {
	start := time.Now()
	logging.TraceContext(ctx, "syncer: SyncLabels", "account", accountID)
	labels, err := b.Labels(ctx)
	if err != nil {
		logging.TraceContext(ctx, "syncer: SyncLabels fetch failed", "account", accountID, "dur", time.Since(start), "err", err)
		return 0, err
	}
	for _, l := range labels {
		if err := e.Store.UpsertLabel(ctx, l); err != nil {
			logging.TraceContext(ctx, "syncer: SyncLabels upsert failed", "account", accountID, "label", l.GmailID, "err", err)
			return 0, err
		}
	}
	e.publish(Change{Kind: LabelsSynced, AccountID: accountID, Count: len(labels)})
	logging.TraceContext(ctx, "syncer: SyncLabels ok", "account", accountID, "count", len(labels), "dur", time.Since(start))
	return len(labels), nil
}

// Backfill lists message ids matching query (empty = all), newest first up to
// max (0 = all), fetches each message's metadata concurrently, and upserts it.
// Individual fetch failures are logged and skipped; it returns the number stored.
func (e *Engine) Backfill(ctx context.Context, b backend.Backend, accountID int64, query string, max int) (int, error) {
	stored, err := e.backfill(ctx, b, accountID, query, max, nil, nil)
	return len(stored), err
}

// backfillFlushEvery commits a partial backfill batch once it has waited this
// long. At Gmail's pace a full batch takes most of a minute to fetch, and the
// mail it holds should not stay invisible for that long.
const backfillFlushEvery = 2 * time.Second

// backfill is Backfill's body; it returns the ids actually committed so Resync
// can seed an honest cursor (see backend.CursorSeeder). Ids in skip were just
// stored by the caller and are not fetched again; p shows the progress.
func (e *Engine) backfill(ctx context.Context, b backend.Backend, accountID int64, query string, max int, skip map[string]bool, p *Progress) ([]string, error) {
	start := time.Now()
	logging.TraceContext(ctx, "syncer: Backfill start", "account", accountID, "query", query, "max", max, "workers", backfillWorkers)
	listed, err := b.SearchIDs(ctx, query, max)
	if err != nil {
		logging.TraceContext(ctx, "syncer: Backfill list ids failed", "account", accountID, "query", query, "err", err)
		return nil, fmt.Errorf("list message ids: %w", err)
	}
	ids := listed
	if len(skip) > 0 {
		ids = make([]string, 0, len(listed))
		for _, id := range listed {
			if !skip[id] {
				ids = append(ids, id)
			}
		}
	}
	logging.TraceContext(ctx, "syncer: Backfill listed ids", "account", accountID, "count", len(listed), "skipped", len(listed)-len(ids))

	// Fetch metadata concurrently, but write in batches: each worker only does
	// network work and hands the converted message to a single collector that
	// commits ~backfillBatch rows per transaction. This keeps the network
	// parallelism while turning N transactions/fsyncs into N/batch.
	//
	// A derived context lets the collector stop the pipeline on a write error:
	// cancel() unblocks the feeder (select on ctx.Done) and aborts in-flight
	// fetches, and the collector keeps draining resCh so no worker blocks on a
	// full buffer — guaranteeing every goroutine unwinds.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// A batch-capable backend (IMAP) fetches a whole chunk in one round-trip, so
	// feed chunks of metadataBatchSize; a per-id backend (Gmail) keeps chunkSize 1
	// so the workers stay 20-wide over individual fetches, exactly as before.
	chunkSize := 1
	if _, ok := b.(backend.BatchMetadataFetcher); ok {
		chunkSize = metadataBatchSize
	}
	var (
		wg    sync.WaitGroup
		idCh  = make(chan []string)
		resCh = make(chan model.Message, backfillWorkers)
	)
	for i := 0; i < backfillWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for chunk := range idCh {
				for _, m := range e.fetchChunk(ctx, b, chunk) {
					resCh <- m
				}
			}
		}()
	}
	go func() { wg.Wait(); close(resCh) }() // close results once all fetchers done

	// Feed id chunks on a goroutine so the collector below runs concurrently and
	// the bounded resCh never deadlocks.
	go func() {
		defer close(idCh)
		for start := 0; start < len(ids); start += chunkSize {
			end := start + chunkSize
			if end > len(ids) {
				end = len(ids)
			}
			select {
			case <-ctx.Done():
				return
			case idCh <- ids[start:end]:
			}
		}
	}()

	var stored []string
	batch := make([]model.Message, 0, backfillBatch)
	lastFlush := time.Now()
	flush := func() error {
		lastFlush = time.Now()
		if len(batch) == 0 {
			return nil
		}
		bstart := time.Now()
		if err := e.Store.UpsertMessages(ctx, batch); err != nil {
			return fmt.Errorf("backfill upsert: %w", err)
		}
		for _, m := range batch {
			stored = append(stored, m.GmailID)
		}
		logging.TraceContext(ctx, "syncer: Backfill batch committed", "account", accountID, "batch", len(batch), "stored", len(stored), "dur", time.Since(bstart))
		e.publish(Change{Kind: BackfillProgress, AccountID: accountID, Count: len(stored)})
		batch = batch[:0]
		return nil
	}
	var flushErr error
	for m := range resCh {
		if flushErr != nil {
			continue // keep draining so workers and the feeder can finish
		}
		batch = append(batch, m)
		if len(batch) >= backfillBatch || time.Since(lastFlush) >= backfillFlushEvery {
			if flushErr = flush(); flushErr != nil {
				cancel() // stop feeding; let the pipeline wind down
			}
		}
		p.Step(len(stored)+len(batch), len(ids), "messages")
	}
	if flushErr != nil {
		logging.TraceContext(ctx, "syncer: Backfill aborted", "account", accountID, "stored", len(stored), "dur", time.Since(start), "err", flushErr)
		return stored, flushErr
	}
	if err := flush(); err != nil {
		logging.TraceContext(ctx, "syncer: Backfill final flush failed", "account", accountID, "stored", len(stored), "dur", time.Since(start), "err", err)
		return stored, err
	}

	e.publish(Change{Kind: BackfillComplete, AccountID: accountID, Count: len(stored)})
	logging.TraceContext(ctx, "syncer: Backfill complete", "account", accountID, "total", len(stored), "dur", time.Since(start), "ctxErr", ctx.Err())
	return stored, ctx.Err()
}

// SearchServer runs a Gmail server-side search (query is Gmail's q= syntax),
// caches the matching messages' metadata that isn't already local, and returns
// the matching message ids (Gmail's relevance order). This lets the user find
// mail beyond the local cache.
//
// progress, when non-nil, is told how many results need fetching once the
// search has listed them, and then each finished fetch (see activity.Steps.Set).
func (e *Engine) SearchServer(ctx context.Context, b backend.Backend, accountID int64, query string, max int, progress func(done, total int)) ([]string, error) {
	ids, err := b.SearchIDs(ctx, query, max)
	if err != nil {
		return nil, fmt.Errorf("search list ids: %w", err)
	}
	missing, err := e.cacheSearchMetadata(ctx, b, accountID, ids, progress)
	if err != nil {
		return nil, err
	}
	logging.TraceContext(ctx, "syncer: SearchServer done", "account", accountID, "query", query, "hits", len(ids), "cached", len(ids)-missing, "fetched_misses", missing)
	return ids, nil
}

// SearchServerPage returns and caches one provider-search page. Providers with
// cursor pagination keep their cursor opaque; older providers get a compatible
// offset token over their existing SearchIDs implementation. progress is as
// for SearchServer.
func (e *Engine) SearchServerPage(ctx context.Context, b backend.Backend, accountID int64, query, pageToken string, limit int, progress func(done, total int)) (backend.SearchPage, error) {
	if limit <= 0 {
		return backend.SearchPage{}, fmt.Errorf("search page limit must be positive")
	}
	var (
		page backend.SearchPage
		err  error
	)
	if pager, ok := b.(backend.SearchPager); ok {
		page, err = pager.SearchIDsPage(ctx, query, pageToken, limit)
	} else {
		page, err = searchIDsOffsetPage(ctx, b, query, pageToken, limit)
	}
	if err != nil {
		return backend.SearchPage{}, fmt.Errorf("search list ids: %w", err)
	}
	if len(page.IDs) > limit {
		return backend.SearchPage{}, fmt.Errorf("search provider returned %d ids for page limit %d", len(page.IDs), limit)
	}
	missing, err := e.cacheSearchMetadata(ctx, b, accountID, page.IDs, progress)
	if err != nil {
		return backend.SearchPage{}, err
	}
	logging.TraceContext(ctx, "syncer: SearchServerPage done", "account", accountID, "query", query, "hits", len(page.IDs), "cached", len(page.IDs)-missing, "fetched_misses", missing, "more", page.Next != "")
	return page, nil
}

func searchIDsOffsetPage(ctx context.Context, b backend.Backend, query, pageToken string, limit int) (backend.SearchPage, error) {
	offset := 0
	if pageToken != "" {
		const prefix = "offset:"
		if !strings.HasPrefix(pageToken, prefix) {
			return backend.SearchPage{}, fmt.Errorf("invalid search page token")
		}
		var err error
		offset, err = strconv.Atoi(strings.TrimPrefix(pageToken, prefix))
		if err != nil || offset < 0 {
			return backend.SearchPage{}, fmt.Errorf("invalid search page token")
		}
	}
	maxInt := int(^uint(0) >> 1)
	if offset > maxInt-limit-1 {
		return backend.SearchPage{}, fmt.Errorf("search page token is too large")
	}
	ids, err := b.SearchIDs(ctx, query, offset+limit+1)
	if err != nil {
		return backend.SearchPage{}, err
	}
	if offset >= len(ids) {
		return backend.SearchPage{}, nil
	}
	end := offset + limit
	if end > len(ids) {
		end = len(ids)
	}
	page := backend.SearchPage{IDs: append([]string(nil), ids[offset:end]...)}
	if end < len(ids) {
		page.Next = fmt.Sprintf("offset:%d", end)
	}
	return page, nil
}

func (e *Engine) cacheSearchMetadata(ctx context.Context, b backend.Backend, accountID int64, ids []string, progress func(done, total int)) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	// Existence check in one IN-query instead of a GetMessage per hit, then fetch
	// only the misses — concurrently, and batched for a backend that supports it
	// (IMAP) — rather than a serial FetchMetadata per uncached id.
	existing, err := e.Store.ExistingMessageIDs(ctx, accountID, ids)
	if err != nil {
		return 0, fmt.Errorf("search existence check: %w", err)
	}
	missing := make([]string, 0, len(ids))
	for _, id := range ids {
		if !existing[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		var step func(n int)
		if progress != nil {
			progress(0, len(missing))
			var finished atomic.Int64
			step = func(n int) { progress(int(finished.Add(int64(n))), len(missing)) }
		}
		fetched, _, _, _ := e.fetchConcurrent(ctx, b, missing, false, step)
		if len(fetched) > 0 {
			if err := e.Store.UpsertMessages(ctx, fetched); err != nil {
				return 0, fmt.Errorf("search upsert: %w", err)
			}
			e.publish(Change{Kind: MessageUpserted, AccountID: accountID})
		}
	}
	return len(missing), nil
}

// HydrateThread caches every provider-side member of a conversation once. A
// capped initial backfill can contain a newer reply without the older message
// that started the thread; providers without server-side conversations are a
// no-op. It returns the number of messages newly added to the cache.
func (e *Engine) HydrateThread(ctx context.Context, b backend.Backend, accountID int64, threadID string) (int, error) {
	fetcher, ok := b.(backend.ThreadMetadataFetcher)
	if !ok {
		return 0, nil
	}
	done, err := e.Store.ThreadHydrated(ctx, accountID, threadID)
	if err != nil {
		return 0, err
	}
	if done {
		return 0, nil
	}

	msgs, err := fetcher.FetchThreadMetadata(ctx, threadID)
	if err != nil {
		return 0, fmt.Errorf("fetch thread metadata: %w", err)
	}
	ids := make([]string, 0, len(msgs))
	for _, m := range msgs {
		ids = append(ids, m.GmailID)
	}
	existing, err := e.Store.ExistingMessageIDs(ctx, accountID, ids)
	if err != nil {
		return 0, fmt.Errorf("check thread messages: %w", err)
	}
	if len(msgs) > 0 {
		if err := e.Store.UpsertMessages(ctx, msgs); err != nil {
			return 0, fmt.Errorf("cache thread metadata: %w", err)
		}
	}
	if err := e.Store.MarkThreadHydrated(ctx, accountID, threadID); err != nil {
		return 0, err
	}
	added := len(msgs) - len(existing)
	logging.TraceContext(ctx, "syncer: HydrateThread done", "account", accountID, "thread", threadID, "messages", len(msgs), "added", added)
	if added > 0 {
		e.publish(Change{Kind: MessageUpserted, AccountID: accountID, ThreadID: threadID, Count: added})
	}
	return added, nil
}

// DeletePermanently removes messages for good (server batchDelete + local
// delete). Used for "Delete forever" from Trash/Spam; cannot be undone.
func (e *Engine) DeletePermanently(ctx context.Context, b backend.Backend, accountID int64, gmailIDs []string) error {
	if len(gmailIDs) == 0 {
		return nil
	}
	if err := b.Delete(ctx, gmailIDs); err != nil {
		return fmt.Errorf("delete permanently: %w", err)
	}
	if err := e.Store.DeleteMessages(ctx, accountID, gmailIDs); err != nil {
		slog.Default().Warn("delete permanently: local", "n", len(gmailIDs), "err", err)
	}
	e.publish(Change{Kind: MessageDeleted, AccountID: accountID})
	return nil
}

// EmptyLabel permanently deletes every message in Trash or Spam (server-side
// list + batchDelete + local delete), returning how many were removed. Used by
// "Empty Trash/Spam"; cannot be undone.
func (e *Engine) EmptyLabel(ctx context.Context, b backend.Backend, accountID int64, labelID string) (int, error) {
	var query string
	switch labelID {
	case model.LabelTrash:
		query = "in:trash"
	case model.LabelSpam:
		query = "in:spam"
	default:
		return 0, fmt.Errorf("can only empty Trash or Spam")
	}
	ids, err := b.SearchIDs(ctx, query, 0)
	if err != nil {
		return 0, fmt.Errorf("empty %s: list: %w", labelID, err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	// Belt and braces before an irreversible bulk delete: never trust the backend
	// to have scoped the query. Any returned id that is cached locally but does
	// NOT carry the target label is dropped (and loudly logged) instead of
	// deleted. Ids we don't have cached are kept — a server-side listing can
	// legitimately reach beyond the local cache (e.g. Gmail trash older than the
	// backfill window).
	existing, err := e.Store.ExistingMessageIDs(ctx, accountID, ids)
	if err != nil {
		return 0, fmt.Errorf("empty %s: verify: %w", labelID, err)
	}
	labeled, err := e.Store.MessageIDsWithLabel(ctx, accountID, labelID, ids)
	if err != nil {
		return 0, fmt.Errorf("empty %s: verify: %w", labelID, err)
	}
	keep := make([]string, 0, len(ids))
	skipped := 0
	for _, id := range ids {
		if existing[id] && !labeled[id] {
			skipped++
			logging.TraceContext(ctx, "syncer: EmptyLabel skipping out-of-scope id", "account", accountID, "label", labelID, "id", id)
			continue
		}
		keep = append(keep, id)
	}
	if skipped > 0 {
		slog.Default().Warn("empty label: backend returned ids outside the label; skipped them",
			"label", labelID, "skipped", skipped, "kept", len(keep))
	}
	if len(keep) == 0 {
		return 0, nil
	}
	if err := b.Delete(ctx, keep); err != nil {
		return 0, fmt.Errorf("empty %s: delete: %w", labelID, err)
	}
	if err := e.Store.DeleteMessages(ctx, accountID, keep); err != nil {
		slog.Default().Warn("empty label: local delete", "n", len(keep), "err", err)
	}
	e.publish(Change{Kind: MessageDeleted, AccountID: accountID})
	return len(keep), nil
}

// FetchBody downloads a message's full body and caches it, marking it fetched.
func (e *Engine) FetchBody(ctx context.Context, b backend.Backend, accountID int64, gmailID string) error {
	return e.fetchBody(ctx, b, accountID, gmailID, false)
}

func (e *Engine) downloadBody(ctx context.Context, b backend.Backend, m model.Message) error {
	start := time.Now()
	gmailID := m.GmailID
	netStart := time.Now()
	body, atts, err := b.FetchBody(ctx, gmailID)
	if err != nil {
		return err
	}
	netDur := time.Since(netStart)
	defer func() {
		slog.Default().Debug("engine: FetchBody", "id", gmailID, "network", netDur, "total", time.Since(start))
	}()
	body.MessageRowID = m.RowID
	if err := e.Store.UpsertBody(ctx, body); err != nil {
		return err
	}
	if err := e.Store.ReplaceAttachments(ctx, m.RowID, atts, model.ReferencedCIDs(body.HTML)); err != nil {
		slog.Default().Warn("store attachments", "id", gmailID, "err", err)
	}
	e.publish(Change{Kind: MessageBodyFetched, AccountID: m.AccountID, GmailID: gmailID, ThreadID: m.ThreadID})
	return nil
}

// htmlBackfillWorkers bounds the concurrency of the one-time HTML backfill. Kept
// low so re-fetching a large cache stays a gentle background trickle rather than
// a startup spike; the Gmail client throttles requests/quota on top of this.
const htmlBackfillWorkers = 4

// BackfillHTMLBodies re-fetches cached messages that have no HTML body and were
// fetched before externalized-HTML support, recovering the HTML that an older
// build dropped when Gmail served a large HTML part via an attachment id. It
// re-fetches at most max messages (newest first), low-concurrency, and stores
// them quietly — no per-message change is published, so a bulk pass can't flood
// the UI; the recovered body is read on the message's next open. Returns the
// number actually re-fetched. A no-op once every body is at the current version.
// progress, when non-nil, is told the size once it is known and then each
// finished message (see activity.Steps.Set).
func (e *Engine) BackfillHTMLBodies(ctx context.Context, b backend.Backend, accountID int64, max int, progress func(done, total int)) (int, error) {
	ctx = backend.WithPriority(ctx, backend.PriorityBackground)
	ids, err := e.Store.MessagesMissingHTML(ctx, accountID, max)
	if err != nil {
		return 0, fmt.Errorf("list missing-html: %w", err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if progress == nil {
		progress = func(int, int) {}
	}
	progress(0, len(ids))
	var (
		sem      = make(chan struct{}, htmlBackfillWorkers)
		wg       sync.WaitGroup
		n        atomic.Int64
		finished atomic.Int64
	)
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(id string) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() { progress(int(finished.Add(1)), len(ids)) }()
			m, err := e.Store.GetMessage(ctx, accountID, id)
			if err != nil {
				slog.Default().Warn("html backfill: get message", "id", id, "err", err)
				return
			}
			body, atts, err := b.FetchBody(ctx, id)
			if err != nil {
				slog.Default().Warn("html backfill: fetch body", "id", id, "err", err)
				return
			}
			body.MessageRowID = m.RowID
			if err := e.Store.UpsertBody(ctx, body); err != nil { // stamps body_fetched = 2
				slog.Default().Warn("html backfill: store body", "id", id, "err", err)
				return
			}
			if err := e.Store.ReplaceAttachments(ctx, m.RowID, atts, model.ReferencedCIDs(body.HTML)); err != nil {
				slog.Default().Warn("html backfill: store attachments", "id", id, "err", err)
			}
			n.Add(1)
		}(id)
	}
	wg.Wait()
	return int(n.Load()), nil
}

// OpenAttachment ensures an attachment's bytes are cached on disk (downloading
// them if needed) and returns the local file path. The file is content-addressed
// by SHA-256 under the attachment cache directory.
func (e *Engine) OpenAttachment(ctx context.Context, b backend.Backend, gmailID string, attID int64) (string, error) {
	a, err := e.Store.GetAttachmentByID(ctx, attID)
	if err != nil {
		return "", err
	}
	if a.DiskPath != "" {
		if _, err := os.Stat(a.DiskPath); err == nil {
			return a.DiskPath, nil
		}
	}
	data, err := b.FetchAttachment(ctx, gmailID, a.GmailAttID)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	dir, err := config.AttachmentsDir()
	if err != nil {
		return "", err
	}
	sub := filepath.Join(dir, sha[:2])
	if err := os.MkdirAll(sub, 0o700); err != nil {
		return "", fmt.Errorf("create attachment dir: %w", err)
	}
	path := filepath.Join(sub, sha+filepath.Ext(a.Filename))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("write attachment: %w", err)
	}
	if err := e.Store.SetAttachmentDownloaded(ctx, attID, sha, path); err != nil {
		return "", err
	}
	return path, nil
}

// maxOutboxAttempts bounds how many times the sweeper retries a queued message.
const maxOutboxAttempts = 5

// Send builds and transmits an outgoing message via Gmail. On a transient
// failure it queues the message to the outbox for the background sweeper to
// retry, and returns the error so the caller can inform the user. After a
// successful send the message arrives in the local cache via incremental sync.
func (e *Engine) Send(ctx context.Context, b backend.Backend, accountID int64, msg model.OutgoingMessage) error {
	if _, err := e.EnqueueSend(ctx, accountID, msg, 0); err != nil {
		return err
	}
	_, err := e.SweepOutbox(ctx, b, accountID)
	return err
}

// EnqueueSend validates and builds an outgoing message, then persists it to the
// outbox with the given not_before watermark (unix seconds; 0 = send ASAP),
// returning the new outbox id. The message is durable the instant this returns:
// the sweeper delivers it once now >= notBefore, so a quit or crash during a
// send's undo window can no longer lose it. Recipient and MIME errors are
// returned synchronously so the caller can keep the message in front of the user
// rather than dropping it.
func (e *Engine) EnqueueSend(ctx context.Context, accountID int64, msg model.OutgoingMessage, notBefore int64) (int64, error) {
	if strings.TrimSpace(msg.To) == "" && strings.TrimSpace(msg.Cc) == "" && strings.TrimSpace(msg.Bcc) == "" {
		return 0, fmt.Errorf("message has no recipient")
	}
	raw, err := backend.BuildMIME(msg)
	if err != nil {
		return 0, err
	}
	// A local draft may have learned its provider draft id during a background
	// autosave after this compose snapshot was gathered. Carry the freshest id
	// into the outbox so delivery can retire the provider draft too.
	if msg.LocalDraftID != "" {
		if d, derr := e.Store.LocalDraft(ctx, msg.LocalDraftID); derr == nil {
			if d.AccountID != accountID {
				return 0, fmt.Errorf("enqueue local draft %q for account %d: %w", msg.LocalDraftID, accountID, store.ErrDraftAccountMismatch)
			}
			if d.ProviderDraftID != "" {
				msg.DraftID = d.ProviderDraftID
			}
		} else if !errors.Is(derr, store.ErrNotFound) {
			return 0, fmt.Errorf("load local draft before enqueue: %w", derr)
		}
	}
	id, err := e.Store.EnqueueOutboxFromDraft(ctx, accountID, msg.ThreadID, msg.DraftID, msg.LocalDraftID, raw, notBefore)
	if err != nil {
		return 0, err
	}
	logging.TraceContext(ctx, "syncer: enqueue send", "account", accountID, "id", id, "not_before", notBefore, "draft", msg.DraftID, "local_draft", msg.LocalDraftID)
	e.publish(Change{Kind: SendStateChanged, AccountID: accountID})
	return id, nil
}

// storeSentMessage fetches a just-sent message's metadata and upserts it, then
// publishes a MessageUpserted carrying its thread id so the UI can drop it into
// the open conversation. Best-effort: the next sync would reconcile it anyway,
// so failures only delay its appearance, they don't lose it.
func (e *Engine) storeSentMessage(ctx context.Context, b backend.Backend, accountID int64, id string) {
	if id == "" {
		return
	}
	m, err := b.FetchMetadata(ctx, id)
	if err != nil {
		slog.Default().Warn("send: fetch sent message", "id", id, "err", err)
		return
	}
	if m.GmailID == "" {
		// Backend returned no usable metadata (e.g. an IMAP send with no APPEND
		// echo); leave it to the next incremental sync rather than upsert a blank row.
		logging.TraceContext(ctx, "syncer: sent message has no metadata; deferring to sync", "id", id)
		return
	}
	if err := e.Store.UpsertMessages(ctx, []model.Message{m}); err != nil {
		slog.Default().Warn("send: store sent message", "id", id, "err", err)
		return
	}
	e.publish(Change{Kind: MessageUpserted, AccountID: accountID, GmailID: id, ThreadID: m.ThreadID})
}

// RetryOutbox requeues a single outbox item (clearing its failed state and
// attempt count) and immediately attempts to send everything sendable for the
// account — used by the user's manual "retry" action.
func (e *Engine) RetryOutbox(ctx context.Context, b backend.Backend, accountID, id int64) error {
	if err := e.Store.RequeueOutbox(ctx, id); err != nil {
		return err
	}
	e.publish(Change{Kind: SendStateChanged, AccountID: accountID})
	_, err := e.SweepOutbox(ctx, b, accountID)
	return err
}

// DiscardOutbox removes a queued, failed, or unconfirmed message. It reports
// whether the message was actually cancelled — false means a sweep already
// claimed or delivered it, so the caller must not present it as unsent.
func (e *Engine) DiscardOutbox(ctx context.Context, accountID, id int64) (bool, error) {
	cancelled, err := e.Store.DeleteOutbox(ctx, id)
	if err != nil {
		return false, err
	}
	e.publish(Change{Kind: SendStateChanged, AccountID: accountID})
	return cancelled, nil
}

// SaveDraft builds an outgoing message and stores it as a Gmail draft. When the
// message carries an existing DraftID it updates that draft in place rather than
// creating a new one (so editing a draft doesn't leave a duplicate).
func (e *Engine) SaveDraft(ctx context.Context, b backend.Backend, accountID int64, msg model.OutgoingMessage) error {
	raw, err := backend.BuildMIME(msg)
	if err != nil {
		return err
	}
	if msg.DraftID != "" {
		_, err = b.UpdateDraft(ctx, msg.DraftID, raw, msg.ThreadID)
		return err
	}
	if _, err := b.SaveDraft(ctx, raw, msg.ThreadID); err != nil {
		return err
	}
	return nil
}

// SaveDraftLocal stores a compose snapshot locally before any network work.
// The returned id is stable across autosaves and makes the draft immediately
// available in the normal Drafts folder while offline.
func (e *Engine) SaveDraftLocal(ctx context.Context, accountID int64, msg model.OutgoingMessage) (string, error) {
	id, err := e.Store.SaveLocalDraft(ctx, accountID, msg)
	if err != nil {
		return "", err
	}
	e.publish(Change{Kind: MessageUpserted, AccountID: accountID, GmailID: id, ThreadID: id})
	return id, nil
}

// failLocalDraft records why a draft failed to sync. The caller is already
// returning that cause, so a failure to record it is only traced.
func (e *Engine) failLocalDraft(ctx context.Context, d model.LocalDraft, cause error) {
	if err := e.Store.FailLocalDraft(ctx, d.LocalID, d.Revision, cause); err != nil {
		logging.TraceContext(ctx, "syncer: record draft sync failure", "local", d.LocalID, "cause", cause, "err", err)
	}
}

// SweepLocalDrafts mirrors queued local edits and deletion tombstones to the
// provider. Synced snapshots remain in SQLite as the offline-authoritative copy
// until the user sends or discards them.
func (e *Engine) SweepLocalDrafts(ctx context.Context, b backend.Backend, accountID int64) (int, error) {
	if b == nil {
		return 0, nil
	}
	done := 0
	for {
		drafts, err := e.Store.PendingLocalDrafts(ctx, accountID, 50)
		if err != nil {
			return done, err
		}
		if len(drafts) == 0 {
			return done, nil
		}
		for _, d := range drafts {
			providerDraftID := d.ProviderDraftID
			if providerDraftID == "" && d.SourceMessageID != "" && !store.IsLocalDraftID(d.SourceMessageID) {
				providerDraftID, err = b.FindDraftID(ctx, d.SourceMessageID)
				if err != nil {
					e.failLocalDraft(ctx, d, err)
					return done, err
				}
			}

			if d.State == store.LocalDraftDeleting {
				if providerDraftID != "" {
					if err := b.DeleteDraft(ctx, providerDraftID); err != nil {
						e.failLocalDraft(ctx, d, err)
						return done, err
					}
				}
				if err := e.Store.CompleteLocalDraft(ctx, d.LocalID); err != nil {
					return done, err
				}
				done++
				continue
			}

			raw, err := backend.BuildMIME(d.Message)
			if err != nil {
				e.failLocalDraft(ctx, d, err)
				return done, err
			}
			var ref model.DraftRef
			if providerDraftID != "" {
				ref, err = b.UpdateDraft(ctx, providerDraftID, raw, d.Message.ThreadID)
			} else {
				ref, err = b.SaveDraft(ctx, raw, d.Message.ThreadID)
			}
			if err != nil {
				e.failLocalDraft(ctx, d, err)
				return done, err
			}
			if ref.DraftID == "" {
				ref.DraftID = providerDraftID
			}
			if err := e.Store.RecordLocalDraftSynced(ctx, d.LocalID, d.Revision, ref); err != nil && !errors.Is(err, store.ErrNotFound) {
				return done, err
			}
			done++
		}
		if len(drafts) < 50 {
			return done, nil
		}
	}
}

// QueueLocalDraftSweep serializes draft mirroring with the account's other
// provider mutations. SQLite remains authoritative if this in-memory nudge is
// dropped; reconnect and the periodic sweeper nudge it again.
func (e *Engine) QueueLocalDraftSweep(accountID int64, b backend.Backend) {
	if b == nil {
		return
	}
	e.mirrorAsync(accountID, func() {
		ctx, cancel := mirrorCtx()
		defer cancel()
		if n, err := e.SweepLocalDrafts(ctx, b, accountID); err != nil {
			slog.Default().Warn("local drafts: mirror to provider", "account", accountID, "completed", n, "err", err)
		}
	})
}

// DiscardDraft removes a draft from the local UI immediately and queues its
// provider deletion. It works without a live backend; the tombstone is retried
// on reconnect rather than turning a right-click into a silent no-op.
func (e *Engine) DiscardDraft(ctx context.Context, b backend.Backend, accountID int64, threadID string) error {
	if store.IsLocalDraftID(threadID) {
		if err := e.Store.MarkLocalDraftDeleting(ctx, threadID); err != nil {
			return err
		}
	} else {
		msgs, err := e.Store.ListThreadMessages(ctx, accountID, threadID)
		if err != nil {
			return err
		}
		if len(msgs) == 0 {
			return store.ErrNotFound
		}
		// The thread can hold delivered messages too (a draft reply sits inside
		// the conversation it answers), so target the DRAFT-labeled message —
		// newest first, matching what the UI shows — not blindly the newest,
		// which after an incoming reply would be someone else's mail.
		draft := &msgs[len(msgs)-1]
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].IsDraft {
				draft = &msgs[i]
				break
			}
		}
		if _, err := e.Store.QueueProviderDraftDelete(ctx, accountID, draft.GmailID, "", draft.ThreadID); err != nil {
			return err
		}
	}
	e.publish(Change{Kind: MessageDeleted, AccountID: accountID, ThreadID: threadID})
	if b != nil {
		e.QueueLocalDraftSweep(accountID, b)
	}
	return nil
}

// SweepOutbox sends eligible queued/failed messages and reconciles unconfirmed
// ones, returning how many new deliveries were confirmed. It runs periodically.
func (e *Engine) SweepOutbox(ctx context.Context, b backend.Backend, accountID int64) (int, error) {
	// Serialize sweeps per account: the lock spans the list→send→mark loop so a
	// second sweep blocks until the first finishes, then re-lists and sees the
	// items already sent (no duplicate delivery). See sweepMus.
	mu := e.sweepMuFor(accountID)
	mu.Lock()
	defer mu.Unlock()

	// Any 'sending' row seen here is a leftover claim from a crashed run (live
	// claims only exist inside a sweep, and sweeps are serialized) — preserve it
	// as unconfirmed before listing; blindly retrying could duplicate delivery.
	if err := e.Store.FailInterruptedSends(ctx, accountID); err != nil {
		return 0, err
	}
	items, err := e.Store.ListSendableOutbox(ctx, accountID, maxOutboxAttempts, e.now().Unix())
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, it := range items {
		// Claim the row before any provider I/O: from here an undo's
		// DiscardOutbox reliably reports "too late", and a discard that already
		// deleted the row (claim fails) reliably stops the send.
		if claimed, cerr := e.Store.ClaimOutbox(ctx, it.ID); cerr != nil {
			return sent, cerr
		} else if !claimed {
			logging.TraceContext(ctx, "syncer: outbox item discarded before send; skipping", "id", it.ID)
			continue
		}
		// An uncertain item may already have been delivered. Reconcile it by the
		// immutable Message-ID, but never send it from a background sweep. IMAP maps
		// this provider-neutral query to SEARCH HEADER Message-ID; Gmail uses its
		// native rfc822msgid search. If the provider has not indexed a Sent copy (or
		// never stores one), the item remains for an explicit user decision.
		if it.State == "uncertain" {
			mid := messageIDOf(it.RFC822)
			if mid == "" {
				if err := e.Store.KeepOutboxUncertain(ctx, it.ID, "Delivery unconfirmed; message has no Message-ID to verify"); err != nil {
					return sent, err
				}
				continue
			}
			ids, searchErr := b.SearchIDs(ctx, "rfc822msgid:"+mid, 1)
			if searchErr != nil || len(ids) == 0 {
				note := "Delivery unconfirmed; check Sent before retrying"
				if searchErr != nil {
					note = "Delivery unconfirmed; Sent verification failed: " + searchErr.Error()
				}
				logging.TraceContext(ctx, "syncer: uncertain outbox remains held", "id", it.ID, "msgid", mid, "err", searchErr)
				if err := e.Store.KeepOutboxUncertain(ctx, it.ID, note); err != nil {
					return sent, err
				}
				continue
			}
			logging.TraceContext(ctx, "syncer: uncertain outbox found at provider", "id", it.ID, "msgid", mid)
			if err := e.Store.MarkOutboxSent(ctx, it.ID); err != nil {
				return sent, err
			}
			e.retireSentDraft(ctx, b, accountID, it)
			e.storeSentMessage(ctx, b, accountID, ids[0])
			e.publish(Change{Kind: SendStateChanged, AccountID: accountID})
			continue
		}
		sentID, err := b.Send(ctx, it.RFC822, it.ThreadID)
		if err != nil {
			mark := e.Store.MarkOutboxFailed
			if errors.Is(err, backend.ErrDeliveryUnknown) {
				mark = e.Store.MarkOutboxUncertain
			}
			if mErr := mark(ctx, it.ID, err.Error()); mErr != nil {
				return sent, mErr
			}
			slog.Default().Warn("outbox: retry failed", "id", it.ID, "attempt", it.Attempts+1, "err", err)
			continue
		}
		if err := e.Store.MarkOutboxSent(ctx, it.ID); err != nil {
			return sent, err
		}
		// The message left the drafts for the outbox; drop the source draft now that
		// it has been delivered, so it doesn't linger as a duplicate.
		e.retireSentDraft(ctx, b, accountID, it)
		// Reflect the sent message in the local cache so it joins the conversation
		// immediately, rather than only after the next incremental sync.
		e.storeSentMessage(ctx, b, accountID, sentID)
		e.publish(Change{Kind: SendStateChanged, AccountID: accountID})
		sent++
	}
	return sent, nil
}

// retireSentDraft removes the draft source after delivery. A local-first draft
// becomes a durable deletion tombstone and is drained on the provider-mirror
// FIFO; this also orders deletion after any autosave already in flight, so that
// autosave cannot recreate an orphan draft after the message was sent.
func (e *Engine) retireSentDraft(ctx context.Context, b backend.Backend, accountID int64, it model.OutboxItem) {
	if it.LocalDraftID != "" {
		if err := e.Store.MarkLocalDraftDeleting(ctx, it.LocalDraftID); err != nil && !errors.Is(err, store.ErrNotFound) {
			slog.Default().Warn("outbox: retire local source draft", "id", it.LocalDraftID, "err", err)
			return
		}
		e.QueueLocalDraftSweep(accountID, b)
		return
	}
	if it.DraftID != "" {
		if err := b.DeleteDraft(ctx, it.DraftID); err != nil {
			slog.Default().Warn("outbox: delete source draft after send", "id", it.DraftID, "err", err)
		}
	}
}

// sweepMuFor returns accountID's sweep mutex, creating it on first use.
func (e *Engine) sweepMuFor(accountID int64) *sync.Mutex {
	e.sweepMuMu.Lock()
	defer e.sweepMuMu.Unlock()
	if e.sweepMus == nil {
		e.sweepMus = map[int64]*sync.Mutex{}
	}
	mu, ok := e.sweepMus[accountID]
	if !ok {
		mu = &sync.Mutex{}
		e.sweepMus[accountID] = mu
	}
	return mu
}

// messageIDOf extracts the Message-ID header (without angle brackets) from a raw
// RFC 5322 message, or "" if absent/unparseable. Used to dedup outbox resends.
func messageIDOf(rfc822 []byte) string {
	m, err := mail.ReadMessage(bytes.NewReader(rfc822))
	if err != nil {
		return ""
	}
	return strings.Trim(m.Header.Get("Message-ID"), "<> ")
}

// ModifyLabelsBatch applies the same label change to many messages: it updates
// every message locally and records the provider mirror in the same transaction,
// publishes a single change, then nudges the ordered mirror queue. This keeps the
// UI instant while making offline work durable across failures and restarts.
func (e *Engine) ModifyLabelsBatch(ctx context.Context, b backend.Backend, accountID int64, gmailIDs []string, add, remove []string) error {
	if len(gmailIDs) == 0 {
		return nil
	}
	start := time.Now()
	// Apply every id and enqueue its provider mirror in one transaction. A crash
	// can therefore leave neither half or both halves, never a local-only action
	// with no record of what the provider still needs.
	if err := e.Store.ModifyLabelsBatchAndEnqueue(ctx, accountID, gmailIDs, add, remove); err != nil {
		return fmt.Errorf("modify labels and enqueue: %w", err)
	}
	// One coarse event (no GmailID) so the UI refreshes once, not per message.
	e.publish(Change{Kind: MessageUpserted, AccountID: accountID})
	slog.Default().Debug("engine: ModifyLabelsBatch (local)",
		"n", len(gmailIDs), "add", add, "remove", remove, "dur", time.Since(start))

	// Drain off the calling path. The durable rows are ordered by id, so an action
	// and a later Undo reach the provider in the order the user made them.
	if b != nil {
		e.QueuePendingLabelSweep(accountID, b)
	}
	return nil
}

// SweepPendingLabelOps applies durable optimistic label mirrors oldest-first.
// The first provider failure stops the pass so a later Undo cannot overtake the
// action it reverses. The failed row remains queued for the next background tick
// or account reconnect.
func (e *Engine) SweepPendingLabelOps(ctx context.Context, b backend.Backend, accountID int64) (int, error) {
	if b == nil {
		return 0, nil
	}
	done := 0
	for {
		ops, err := e.Store.PendingLabelOps(ctx, accountID, 100)
		if err != nil {
			return done, err
		}
		if len(ops) == 0 {
			return done, nil
		}
		for _, op := range ops {
			if err := b.ApplyLabels(ctx, op.MessageIDs, op.Add, op.Remove); err != nil {
				if ferr := e.Store.FailPendingLabelOp(ctx, op.ID, err); ferr != nil {
					return done, errors.Join(err, ferr)
				}
				return done, err
			}
			if err := e.Store.CompletePendingLabelOp(ctx, op.ID); err != nil {
				return done, err
			}
			done++
		}
		if len(ops) < 100 {
			return done, nil
		}
	}
}

// QueuePendingLabelSweep serializes a durable-label drain with the account's
// other provider mirrors. Dropping this in-memory nudge is harmless: the rows
// remain in SQLite and the periodic sweeper/reconnect will nudge it again.
func (e *Engine) QueuePendingLabelSweep(accountID int64, b backend.Backend) {
	if b == nil {
		return
	}
	e.mirrorAsync(accountID, func() {
		ctx, cancel := mirrorCtx()
		defer cancel()
		if n, err := e.SweepPendingLabelOps(ctx, b, accountID); err != nil {
			slog.Default().Warn("pending labels: mirror to provider", "account", accountID, "completed", n, "err", err)
		}
	})
}

// mirrorAsync runs fn on accountID's serial mirror queue, off the caller's path
// but preserving submission order: a single goroutine per account drains a FIFO
// channel, so mirror operations apply one-at-a-time in the order they were
// enqueued. This keeps an action and its Undo from racing to the provider. The
// channel is buffered so the (already background) caller returns immediately; a
// backlog deep enough to fill it just applies backpressure.
//
// The send happens under mirrorMu so StopAccount (which closes the channel
// under the same lock) can never close it mid-send. The send is non-blocking:
// mirrorMu is engine-wide, so blocking on a full buffer (a drain wedged on a
// dead provider with 128 ops queued) would freeze label operations and
// StopAccount for every account. A full queue drops the op instead — the same
// contract as a failed mirror: the next incremental sync reconciles.
func (e *Engine) mirrorAsync(accountID int64, fn func()) {
	e.mirrorMu.Lock()
	defer e.mirrorMu.Unlock()
	ch, ok := e.mirror[accountID]
	if !ok {
		if e.mirror == nil {
			e.mirror = make(map[int64]chan func())
			e.mirrorDone = make(map[int64]chan struct{})
		}
		ch = make(chan func(), 128)
		done := make(chan struct{})
		e.mirror[accountID] = ch
		e.mirrorDone[accountID] = done
		logging.Trace("syncer: mirror queue started", "account", accountID)
		go func() {
			defer close(done)
			for f := range ch {
				f()
			}
			logging.Trace("syncer: mirror queue drained and stopped", "account", accountID)
		}()
	}
	select {
	case ch <- fn:
	default:
		slog.Default().Warn("mirror queue full; dropping mirror op (next sync reconciles)", "account", accountID, "queued", len(ch))
	}
}

// MirrorOp enqueues fn on accountID's ordered mirror queue, after any
// already-queued label mirrors. Use it for provider bookkeeping that must not
// overtake a pending label change — e.g. deleting a snooze wake-time label
// only after the modify that removed it from its last thread has landed. fn
// must bound its own work (use mirrorCtx-style timeouts).
func (e *Engine) MirrorOp(accountID int64, fn func()) { e.mirrorAsync(accountID, fn) }

// MirrorCtx returns the bounded context a queued mirror operation should run
// under (mirrors deliberately outlive the UI action that queued them).
func MirrorCtx() (context.Context, context.CancelFunc) { return mirrorCtx() }

// mirrorOpTimeout bounds one queued mirror operation. The mirror queue is a
// single drain goroutine per account, so an unbounded op (the provider clients
// bound single requests, but retries can stack) would stall every mirror queued
// behind it and eventually fill the buffer. Generous — a mirror is one batch
// call plus retries; a failure is reconciled by the next incremental sync.
const mirrorOpTimeout = 3 * time.Minute

// mirrorCtx returns the bounded context a queued mirror operation runs under
// (mirrors deliberately outlive the UI action that queued them, so they can't
// use the caller's ctx).
func mirrorCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), mirrorOpTimeout)
}

// StopAccount releases the engine's per-account resources — today the mirror
// queue: it is closed (the drain goroutine finishes any already-queued mirrors,
// then exits) and forgotten, so a later start for the same account gets a fresh
// queue instead of a leaked goroutine whose queued closures capture the old,
// torn-down backend across a reconnect. Callers should invoke it whenever an
// account's runtime is stopped (remove, reconnect).
//
// The returned channel closes once the drain goroutine has finished the queued
// mirrors — wait on it (bounded) before closing the account's backend, so
// already-queued label changes reach the provider instead of failing against a
// closed connection. For an account with no queue it is already closed.
func (e *Engine) StopAccount(accountID int64) <-chan struct{} {
	e.mirrorMu.Lock()
	defer e.mirrorMu.Unlock()
	ch, ok := e.mirror[accountID]
	if !ok {
		logging.Trace("syncer: stop account (no mirror queue)", "account", accountID)
		done := make(chan struct{})
		close(done)
		return done
	}
	done := e.mirrorDone[accountID]
	delete(e.mirror, accountID)
	delete(e.mirrorDone, accountID)
	close(ch)
	logging.Trace("syncer: stop account (mirror queue closed)", "account", accountID, "queued", len(ch))
	return done
}

// MarkLabelRead marks every unread message in a label as read through the same
// durable optimistic path as every other label mutation.
func (e *Engine) MarkLabelRead(ctx context.Context, b backend.Backend, accountID int64, labelID string) error {
	defer func(start time.Time) {
		slog.Default().Debug("engine: MarkLabelRead", "label", labelID, "dur", time.Since(start))
	}(time.Now())
	ids, err := e.Store.UnreadIDsByLabel(ctx, accountID, labelID)
	if err != nil {
		return fmt.Errorf("mark label read: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	if err := e.Store.ModifyLabelsBatchAndEnqueue(ctx, accountID, ids, nil, []string{model.LabelUnread}); err != nil {
		return fmt.Errorf("mark label read: %w", err)
	}
	e.publish(Change{Kind: LabelsSynced, AccountID: accountID})
	if b != nil {
		e.QueuePendingLabelSweep(accountID, b)
	}
	return nil
}

// Incremental applies provider changes since the account's stored cursor:
// additions and label changes are re-fetched and upserted, deletions removed.
// It returns ErrHistoryExpired if the cursor is too old to use.
func (e *Engine) Incremental(ctx context.Context, b backend.Backend, accountID int64) (int, error) {
	return e.IncrementalWithProgress(ctx, b, accountID, nil)
}

// inboxRefreshAfter is how long after the last completed pass a sync counts as
// a catch-up and corrects the inbox first (see refreshInbox).
const inboxRefreshAfter = 10 * time.Minute

// inboxListMax caps the inbox listing. A larger inbox is still corrected, but
// only by adding what is listed: a message missing from a partial listing may
// simply be past the cap, so nothing is removed from the cached inbox.
const inboxListMax = 5000

// inboxFetchMax caps how many uncached inbox messages one inbox refresh fetches,
// newest first: more than a screenful, and few enough to land within seconds at
// Gmail's pace. Older ones arrive with the change log or stay as uncached as
// they were.
const inboxFetchMax = 100

// incrementalBatch is how many fetched messages an incremental pass commits per
// checkpoint.
const incrementalBatch = 20

// inboxCheckEvery is how often a long catch-up's background phase stops to
// bring the inbox up to date, so new mail is not held behind it.
const inboxCheckEvery = time.Minute

// IncrementalWithProgress is Incremental reporting to p (nil reports nothing).
//
// The visible inbox goes first. After a gap it is listed and corrected before
// anything else (refreshInbox); then the change log is read, cached messages
// take their new labels straight from it (a provider message never changes
// after delivery, so labels are the whole update), new inbox mail is fetched
// next, and everything else last at background priority, newest first.
func (e *Engine) IncrementalWithProgress(ctx context.Context, b backend.Backend, accountID int64, p *Progress) (int, error) {
	mu := e.syncMuFor(accountID)
	mu.Lock()
	defer mu.Unlock()
	defer func(start time.Time) {
		slog.Default().Debug("engine: Incremental", "account", accountID, "dur", time.Since(start))
	}(time.Now())
	logging.TraceContext(ctx, "syncer: Incremental start", "account", accountID)
	acc, err := e.Store.GetAccountByID(ctx, accountID)
	if err != nil {
		return 0, err
	}
	if acc.SyncCursor == "" {
		logging.TraceContext(ctx, "syncer: Incremental no cursor; backfill first", "account", accountID)
		return 0, fmt.Errorf("account %d has no sync cursor; backfill first", accountID)
	}
	inboxCtx := backend.WithPriority(ctx, backend.PriorityInbox)
	changed := 0
	if e.inboxRefreshDue(accountID) {
		n, _, rerr := e.refreshInbox(inboxCtx, b, accountID, p)
		changed += n
		if rerr != nil {
			if cerr := ctx.Err(); cerr != nil {
				return changed, fmt.Errorf("incremental interrupted: %w", cerr)
			}
			// The change log below covers the same ground, only later.
			logging.TraceContext(ctx, "syncer: Incremental inbox refresh failed; continuing", "account", accountID, "err", rerr)
		}
	}

	batch, err := e.Store.LoadSyncBatch(ctx, accountID)
	if err != nil {
		return changed, err
	}
	resumed := batch != nil
	if batch == nil || batch.Cursor != acc.SyncCursor {
		changes, deletes, next, err := e.changeLog(inboxCtx, b, acc.SyncCursor, p)
		if err != nil {
			if errors.Is(err, backend.ErrCursorExpired) {
				logging.TraceContext(ctx, "syncer: Incremental cursor expired -> resync required", "account", accountID, "cursor", acc.SyncCursor, "err", err)
				return changed, ErrHistoryExpired
			}
			logging.TraceContext(ctx, "syncer: Incremental changes failed", "account", accountID, "cursor", acc.SyncCursor, "err", err)
			return changed, fmt.Errorf("incremental changes: %w", err)
		}
		n, inbox, rest, err := e.applyChangeLabels(ctx, accountID, changes)
		changed += n
		if err != nil {
			return changed, err
		}
		batch = &store.SyncBatch{Cursor: acc.SyncCursor, Next: next, Upserts: append(inbox, rest...), Inbox: len(inbox), Deletes: deletes}
		if len(batch.Upserts) > 0 || len(deletes) > 0 {
			if err := e.Store.SaveSyncBatch(ctx, accountID, *batch, nil); err != nil {
				return changed, err
			}
		}
	}
	upserts, deletes, next := batch.Upserts, batch.Deletes, batch.Next
	inboxN := min(max(batch.Inbox, 0), len(upserts))
	logging.TraceContext(ctx, "syncer: Incremental pending", "account", accountID, "resumed", resumed, "cursor", acc.SyncCursor, "next", next, "upserts", len(upserts), "inbox", inboxN, "deletes", len(deletes))

	if len(deletes) > 0 {
		dstart := time.Now()
		if err := e.Store.DeleteMessages(ctx, accountID, deletes); err != nil {
			return changed, err
		}
		logging.TraceContext(ctx, "syncer: Incremental deleted", "account", accountID, "count", len(deletes), "dur", time.Since(dstart))
		// One event per id so per-message consumers still see each deletion; the
		// UI coalesces the resulting refresh.
		for _, id := range deletes {
			e.publish(Change{Kind: MessageDeleted, AccountID: accountID, GmailID: id})
		}
		changed += len(deletes)
	}

	batch.Deletes = nil
	// Keep the provider range fixed until all of its work is applied. A later
	// Changes call may include newer edits to ids already saved in this range.
	// Inbox mail is fetched first and at inbox priority; the rest is background
	// work, shown as its own row when there is enough of it to take a while.
	var failedIDs []string
	failedInbox := 0
	rest := len(upserts) - inboxN
	restFetched := 0
	lastInboxCheck := time.Now()
	// The bar counts requests as they finish. The rest of a long catch-up has
	// its own row and bar; otherwise one bar on "Checking mail" covers every
	// fetch of the pass.
	ownRow := rest >= progressRowMin
	position := func(start int) (base, total int) {
		switch {
		case !ownRow:
			return start, len(upserts)
		case start < inboxN:
			return start, inboxN
		default:
			return start - inboxN, rest
		}
	}
	for start := 0; start < len(upserts); {
		if err := ctx.Err(); err != nil {
			return changed, fmt.Errorf("incremental interrupted: %w", err)
		}
		inInbox := start < inboxN
		fetchCtx := inboxCtx
		end := min(start+incrementalBatch, len(upserts))
		if inInbox {
			end = min(end, inboxN)
		} else {
			fetchCtx = backend.WithPriority(ctx, backend.PriorityBackground)
			if start == inboxN && ownRow {
				p.Phase(LabelSyncingOther, changeNote(changed))
			}
			// The bulk of a long catch-up takes minutes, and holds this account's
			// sync loop meanwhile: keep the inbox current while it runs.
			if time.Since(lastInboxCheck) >= inboxCheckEvery {
				lastInboxCheck = time.Now()
				n, _, err := e.refreshInbox(inboxCtx, b, accountID, nil)
				changed += n
				if err != nil {
					logging.TraceContext(ctx, "syncer: Incremental mid-catch-up inbox refresh failed", "account", accountID, "err", err)
				}
			}
		}
		// Inbox mail comes with its body, stored in the same transaction, so it
		// never shows in the list before it can be opened without a download.
		base, total := position(start)
		p.Step(base, total, "messages") // the bar shows from the first request
		var finished atomic.Int64
		step := func(n int) { p.Step(base+int(finished.Add(int64(n))), total, "messages") }
		msgs, bodies, fetchedIDs, failed := e.fetchConcurrent(fetchCtx, b, upserts[start:end], inInbox, step)
		if err := ctx.Err(); err != nil {
			return changed, fmt.Errorf("incremental fetch interrupted: %w", err)
		}
		failedIDs = append(failedIDs, failed...)
		if inInbox {
			failedInbox += len(failed)
		}
		batch.Upserts = append(append([]string(nil), failedIDs...), upserts[end:]...)
		batch.Inbox = failedInbox + max(inboxN-end, 0)
		if err := e.Store.SaveSyncBatchWithBodies(ctx, accountID, *batch, msgs, bodies); err != nil {
			return changed, err
		}
		e.clearFetchFailures(accountID, fetchedIDs)
		for _, m := range msgs {
			e.publish(Change{Kind: MessageUpserted, AccountID: accountID, GmailID: m.GmailID, ThreadID: m.ThreadID})
		}
		changed += len(msgs)
		if !inInbox {
			restFetched += len(msgs)
			if ownRow {
				p.Note(activity.Plural(restFetched, "message", "messages"))
			}
		}
		logging.TraceContext(ctx, "syncer: Incremental checkpoint", "account", accountID, "inbox", inInbox, "saved", len(msgs), "withBodies", len(bodies), "remaining", len(batch.Upserts))
		start = end
	}
	if len(failedIDs) > 0 && e.noteFetchFailures(accountID, failedIDs) {
		logging.TraceContext(ctx, "syncer: Incremental holding cursor (transient fetch failure)", "account", accountID, "failed", len(failedIDs))
		e.markSynced(accountID)
		return changed, nil
	}

	// An idle tick usually produces an identical cursor (IMAP cursors carry the
	// full per-folder UID sets — tens of KB); skip the WAL write + fsync then.
	if resumed || next != acc.SyncCursor || len(upserts) > 0 || len(deletes) > 0 {
		if err := e.Store.SetSyncCursor(ctx, accountID, next); err != nil {
			return changed, err
		}
	} else {
		logging.TraceContext(ctx, "syncer: Incremental cursor unchanged; write skipped", "account", accountID)
	}
	e.markSynced(accountID)
	logging.TraceContext(ctx, "syncer: Incremental done", "account", accountID, "changed", changed, "next", next)
	return changed, nil
}

// changeNote is how a row reads once it has done n changes ("" for none).
func changeNote(n int) string {
	if n == 0 {
		return ""
	}
	return activity.Plural(n, "change", "changes")
}

// changeLog reads the provider's changes since cursor, with each message's
// labels when the backend can say (backend.ChangeLogger). A multi-page read
// shows its progress on p's open row.
func (e *Engine) changeLog(ctx context.Context, b backend.Backend, cursor string, p *Progress) ([]backend.MessageChange, []string, string, error) {
	if cl, ok := b.(backend.ChangeLogger); ok {
		return cl.ChangeLog(ctx, cursor, func(done, total int) { p.Step(done, total, "") })
	}
	upserts, deletes, next, err := b.Changes(ctx, cursor)
	if err != nil {
		return nil, nil, "", err
	}
	changes := make([]backend.MessageChange, len(upserts))
	for i, id := range upserts {
		changes[i] = backend.MessageChange{ID: id}
	}
	return changes, deletes, next, nil
}

// applyChangeLabels gives every cached message in changes the labels the change
// log reported, and splits what is left to fetch into inbox mail and the rest,
// each in the log's order. It returns how many cached messages changed.
func (e *Engine) applyChangeLabels(ctx context.Context, accountID int64, changes []backend.MessageChange) (int, []string, []string, error) {
	var sets []store.MessageLabels
	for _, c := range changes {
		if c.Labels != nil {
			sets = append(sets, store.MessageLabels{GmailID: c.ID, Labels: c.Labels})
		}
	}
	res, err := e.Store.ApplyLabelSets(ctx, accountID, sets)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("apply change labels: %w", err)
	}
	for _, m := range res.Changed {
		e.publish(Change{Kind: MessageUpserted, AccountID: accountID, GmailID: m.GmailID, ThreadID: m.ThreadID})
	}
	handled := make(map[string]bool, len(res.Changed)+len(res.Unchanged))
	for _, m := range res.Changed {
		handled[m.GmailID] = true
	}
	for _, id := range res.Unchanged {
		handled[id] = true
	}
	pending := make(map[string]bool, len(res.Pending))
	for _, id := range res.Pending {
		pending[id] = true
	}
	var inbox, rest []string
	for _, c := range changes {
		switch {
		case handled[c.ID]:
		case !pending[c.ID] && c.Inbox:
			inbox = append(inbox, c.ID)
		default:
			// Includes messages awaiting their own label mirror: fetched last, by
			// which time the mirror has usually landed.
			rest = append(rest, c.ID)
		}
	}
	logging.TraceContext(ctx, "syncer: change labels applied", "account", accountID, "changes", len(changes),
		"changed", len(res.Changed), "unchanged", len(res.Unchanged), "pending", len(res.Pending), "fetch_inbox", len(inbox), "fetch_rest", len(rest))
	return len(res.Changed), inbox, rest, nil
}

// inboxRefreshDue reports whether accountID's next pass should correct the
// inbox first: its first in this process, or one after a long gap.
func (e *Engine) inboxRefreshDue(accountID int64) bool {
	e.syncedMu.Lock()
	defer e.syncedMu.Unlock()
	last, ok := e.syncedAt[accountID]
	return !ok || e.now().Sub(last) > inboxRefreshAfter
}

func (e *Engine) markSynced(accountID int64) {
	e.syncedMu.Lock()
	defer e.syncedMu.Unlock()
	if e.syncedAt == nil {
		e.syncedAt = make(map[int64]time.Time)
	}
	e.syncedAt[accountID] = e.now()
}

// refreshInbox corrects the cached inbox against the provider's current one
// (backend.InboxLister): membership and read state, then the newest uncached
// inbox messages are fetched. It is how a sync after a long gap shows the right
// inbox within seconds — reading a week of Gmail history first takes tens of
// requests. It returns the number of messages changed or fetched and the ids it
// fetched; a backend without the capability is a no-op.
func (e *Engine) refreshInbox(ctx context.Context, b backend.Backend, accountID int64, p *Progress) (int, []string, error) {
	lister, ok := b.(backend.InboxLister)
	if !ok {
		return 0, nil, nil
	}
	start := time.Now()
	logging.TraceContext(ctx, "syncer: inbox refresh start", "account", accountID)
	snap, err := lister.ListInbox(ctx, inboxListMax)
	if err != nil {
		logging.TraceContext(ctx, "syncer: inbox refresh list failed", "account", accountID, "err", err)
		return 0, nil, fmt.Errorf("list inbox: %w", err)
	}
	rec, err := e.Store.ReconcileInbox(ctx, accountID, store.InboxState{IDs: snap.IDs, Unread: snap.Unread, Complete: snap.Complete})
	if err != nil {
		return 0, nil, err
	}
	for _, m := range rec.Changed {
		e.publish(Change{Kind: MessageUpserted, AccountID: accountID, GmailID: m.GmailID, ThreadID: m.ThreadID})
	}
	missing := rec.Missing
	if len(missing) > inboxFetchMax {
		logging.TraceContext(ctx, "syncer: inbox refresh capping fetch", "account", accountID, "missing", len(missing), "cap", inboxFetchMax)
		missing = missing[:inboxFetchMax]
	}
	var fetched []string
	for i := 0; i < len(missing); i += incrementalBatch {
		end := min(i+incrementalBatch, len(missing))
		p.Step(i, len(missing), "messages")
		var finished atomic.Int64
		step := func(n int) { p.Step(i+int(finished.Add(int64(n))), len(missing), "messages") }
		msgs, bodies, ids, _ := e.fetchConcurrent(ctx, b, missing[i:end], true, step)
		if err := ctx.Err(); err != nil {
			return len(rec.Changed) + len(fetched), fetched, err
		}
		if err := e.Store.UpsertMessagesWithBodies(ctx, msgs, bodies); err != nil {
			return len(rec.Changed) + len(fetched), fetched, fmt.Errorf("store inbox messages: %w", err)
		}
		for _, m := range msgs {
			e.publish(Change{Kind: MessageUpserted, AccountID: accountID, GmailID: m.GmailID, ThreadID: m.ThreadID})
		}
		fetched = append(fetched, ids...)
	}
	e.syncedMu.Lock()
	if e.inboxDone == nil {
		e.inboxDone = make(map[int64]inboxRefresh)
	}
	e.inboxDone[accountID] = inboxRefresh{at: e.now(), fetched: fetched}
	e.syncedMu.Unlock()
	logging.TraceContext(ctx, "syncer: inbox refresh done", "account", accountID, "inbox", len(snap.IDs), "complete", snap.Complete,
		"changed", len(rec.Changed), "missing", len(rec.Missing), "fetched", len(fetched), "dur", time.Since(start))
	return len(rec.Changed) + len(fetched), fetched, nil
}

// inboxReuseWithin is how recent an inbox refresh Resync reuses instead of
// running its own.
const inboxReuseWithin = 2 * time.Minute

// recentInboxRefresh returns the ids the account's last inbox refresh fetched
// when it ran within inboxReuseWithin.
func (e *Engine) recentInboxRefresh(accountID int64) ([]string, bool) {
	e.syncedMu.Lock()
	defer e.syncedMu.Unlock()
	r, ok := e.inboxDone[accountID]
	if !ok || e.now().Sub(r.at) > inboxReuseWithin {
		return nil, false
	}
	return r.fetched, true
}

// Resync recovers from an expired history watermark — the ErrHistoryExpired that
// Incremental returns once an account has been offline past Gmail's history
// retention window. It captures the current historyId, re-backfills the newest
// max messages (upserting — it never truncates the cache), then advances the
// watermark so incremental sync resumes from a valid point. Without this an
// expired watermark leaves the account stuck failing every incremental forever,
// so new mail never appears.
//
// The watermark is captured before backfilling (so mail arriving during the
// backfill isn't missed) but stored only after it succeeds (so a failed backfill
// never advances past un-fetched history). The inbox is corrected first
// (refreshInbox), so its membership and read state are right even for messages
// older than the backfill reaches; other deletions and label changes made while
// the watermark was expired aren't reconciled — a full-mailbox diff isn't worth
// its cost here.
//
// A backend whose cursor enumerates message state rather than a change log
// (backend.CursorSeeder — IMAP) instead gets its cursor built from exactly the
// ids the backfill stored: seeding from the pre-backfill Profile snapshot would
// mark every UID the cap skipped as already-seen, hiding them forever.
func (e *Engine) Resync(ctx context.Context, b backend.Backend, accountID int64, max int) (int, error) {
	return e.ResyncWithProgress(ctx, b, accountID, max, nil)
}

// ResyncWithProgress is Resync reporting to p (nil reports nothing).
func (e *Engine) ResyncWithProgress(ctx context.Context, b backend.Backend, accountID int64, max int, p *Progress) (int, error) {
	mu := e.syncMuFor(accountID)
	mu.Lock()
	defer mu.Unlock()
	start := time.Now()
	logging.TraceContext(ctx, "syncer: Resync start", "account", accountID, "max", max)
	inboxCtx := backend.WithPriority(ctx, backend.PriorityInbox)
	prof, err := b.Profile(inboxCtx)
	if err != nil {
		logging.TraceContext(ctx, "syncer: Resync profile failed", "account", accountID, "err", err)
		return 0, fmt.Errorf("resync: profile: %w", err)
	}
	watermark := prof.Cursor
	logging.TraceContext(ctx, "syncer: Resync captured watermark", "account", accountID, "historyId", watermark)
	var changed int
	var rerr error
	inboxIDs, fresh := e.recentInboxRefresh(accountID)
	if fresh {
		logging.TraceContext(ctx, "syncer: Resync reusing inbox refresh", "account", accountID, "fetched", len(inboxIDs))
	} else {
		changed, inboxIDs, rerr = e.refreshInbox(inboxCtx, b, accountID, p)
	}
	if rerr != nil {
		if cerr := ctx.Err(); cerr != nil {
			return changed, fmt.Errorf("resync: %w", cerr)
		}
		logging.TraceContext(ctx, "syncer: Resync inbox refresh failed; continuing", "account", accountID, "err", rerr)
	}
	p.Phase(LabelSyncingRecent, changeNote(changed))
	skip := make(map[string]bool, len(inboxIDs))
	for _, id := range inboxIDs {
		skip[id] = true
	}
	stored, err := e.backfill(backend.WithPriority(ctx, backend.PriorityBackground), b, accountID, "", max, skip, p)
	storedIDs := append(append([]string(nil), inboxIDs...), stored...)
	n := changed + len(stored)
	if err != nil {
		logging.TraceContext(ctx, "syncer: Resync backfill failed", "account", accountID, "stored", n, "err", err)
		return n, fmt.Errorf("resync: backfill: %w", err)
	}
	p.Note(activity.Plural(len(stored), "message", "messages"))
	if seeder, ok := b.(backend.CursorSeeder); ok {
		cur, serr := seeder.SeedCursor(ctx, storedIDs)
		if serr != nil {
			logging.TraceContext(ctx, "syncer: Resync seed cursor failed", "account", accountID, "err", serr)
			return n, fmt.Errorf("resync: seed cursor: %w", serr)
		}
		logging.TraceContext(ctx, "syncer: Resync using seeded cursor (backfilled ids only)", "account", accountID, "stored", len(storedIDs), "cursor_bytes", len(cur))
		watermark = cur
	}
	if err := e.Store.SetSyncCursor(ctx, accountID, watermark); err != nil {
		logging.TraceContext(ctx, "syncer: Resync set cursor failed", "account", accountID, "historyId", watermark, "err", err)
		return n, fmt.Errorf("resync: set cursor: %w", err)
	}
	e.markSynced(accountID)
	logging.TraceContext(ctx, "syncer: Resync done", "account", accountID, "stored", n, "historyId", watermark, "dur", time.Since(start))
	return n, nil
}

// fetchConcurrent fetches each id's metadata in parallel (bounded by
// backfillWorkers) and returns the converted messages and their ids in input
// order. An id that is genuinely gone (backend.ErrNotFound) is skipped silently.
// Any other fetch error is transient (network blip, exhausted retries); the
// failing ids are returned so the caller can decline to advance the sync cursor
// past a message it hasn't actually stored yet. Each goroutine writes its own
// slot, so there is no shared-state contention.
//
// When withBodies is set and the backend is a backend.FullFetcher, it also
// returns each message's body, keyed by id, from the same request. Inbox mail
// is fetched this way so it is stored with its body and opening it never waits
// for a download; a backend without the capability returns no bodies, and the
// body prefetch fills them in. progress, when non-nil, is called with the
// number of ids each finished request covered (failed ones included), from the
// fetching goroutines.
func (e *Engine) fetchConcurrent(ctx context.Context, b backend.Backend, ids []string, withBodies bool, progress func(n int)) (msgs []model.Message, bodies map[string]store.FetchedBody, fetchedIDs, failedIDs []string) {
	if len(ids) == 0 {
		return nil, nil, nil, nil
	}
	full, _ := b.(backend.FullFetcher)
	if !withBodies {
		full = nil
	}
	// Prefer a batched fetch when the backend supports it (IMAP: one FETCH per
	// ~200 ids per folder instead of one round-trip per message). Gmail has no
	// batch metadata endpoint and falls through to the per-id path below.
	if bf, ok := b.(backend.BatchMetadataFetcher); ok && full == nil {
		msgs, fetchedIDs, failedIDs = e.fetchMetadataBatched(ctx, bf, ids, progress)
		return msgs, nil, fetchedIDs, failedIDs
	}
	logging.TraceContext(ctx, "syncer: fetch messages", "n", len(ids), "withBodies", full != nil)
	type slot struct {
		msg       model.Message
		body      *store.FetchedBody
		ok        bool
		transient bool
	}
	slots := make([]slot, len(ids))
	sem := make(chan struct{}, backfillWorkers)
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, id string) {
			defer wg.Done()
			defer func() { <-sem }()
			if progress != nil {
				defer progress(1)
			}
			var (
				msg  model.Message
				body *store.FetchedBody
				err  error
			)
			if full != nil {
				var fm backend.FullMessage
				fm, err = full.FetchFull(ctx, id)
				msg, body = fm.Message, &store.FetchedBody{Body: fm.Body, Attachments: fm.Attachments}
			} else {
				msg, err = b.FetchMetadata(ctx, id)
			}
			if err != nil {
				gone := errors.Is(err, backend.ErrNotFound)
				slog.Default().Warn("incremental: fetch message", "id", id, "gone", gone, "withBody", full != nil, "err", err)
				slots[i] = slot{transient: !gone}
				return
			}
			slots[i] = slot{msg: msg, body: body, ok: true}
		}(i, id)
	}
	wg.Wait()

	msgs = make([]model.Message, 0, len(ids))
	fetchedIDs = make([]string, 0, len(ids))
	for i, s := range slots {
		if s.ok {
			msgs = append(msgs, s.msg)
			fetchedIDs = append(fetchedIDs, ids[i])
			if s.body != nil {
				if bodies == nil {
					bodies = make(map[string]store.FetchedBody, len(ids))
				}
				bodies[s.msg.GmailID] = *s.body
			}
		}
		if s.transient {
			failedIDs = append(failedIDs, ids[i])
		}
	}
	return msgs, bodies, fetchedIDs, failedIDs
}

// fetchChunk fetches metadata for a chunk of ids for backfill, using the
// backend's batch fetcher when it has one (IMAP: one FETCH per chunk) and falling
// back to a per-id loop otherwise (Gmail). Fetch failures are logged and skipped —
// backfill is best-effort: a skipped id simply isn't stored this pass and
// resurfaces on a later sync (Resync seeds its cursor from the ids actually
// stored, so nothing is silently marked already-seen).
func (e *Engine) fetchChunk(ctx context.Context, b backend.Backend, ids []string) []model.Message {
	if bf, ok := b.(backend.BatchMetadataFetcher); ok {
		msgs, err := bf.FetchMetadataBatch(ctx, ids)
		if err != nil {
			slog.Default().Warn("backfill: fetch metadata batch", "n", len(ids), "err", err)
			return nil
		}
		return msgs
	}
	out := make([]model.Message, 0, len(ids))
	for _, id := range ids {
		msg, err := b.FetchMetadata(ctx, id)
		if err != nil {
			slog.Default().Warn("backfill: fetch metadata", "id", id, "err", err)
			continue
		}
		out = append(out, msg)
	}
	return out
}

// metadataBatchSize is how many ids each batched metadata call requests. Chunking
// lets the calls run concurrently (using the backend's connection pool) and bounds
// any single provider operation.
const metadataBatchSize = 200

// fetchMetadataBatched fetches ids via the backend's batch fetcher, splitting them
// into fixed-size chunks fetched concurrently. A chunk that fails at the transport
// layer reports all its ids as failed (so the caller holds the sync cursor and
// retries), while ids simply absent from a successful chunk's result are treated
// as gone — mirroring the per-id path's ErrNotFound handling. fetchedIDs is built
// from the returned messages so it stays parallel to msgs.
func (e *Engine) fetchMetadataBatched(ctx context.Context, bf backend.BatchMetadataFetcher, ids []string, progress func(n int)) (msgs []model.Message, fetchedIDs, failedIDs []string) {
	var chunks [][]string
	for start := 0; start < len(ids); start += metadataBatchSize {
		end := start + metadataBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		chunks = append(chunks, ids[start:end])
	}
	type result struct {
		msgs      []model.Message
		transient bool
	}
	results := make([]result, len(chunks))
	sem := make(chan struct{}, backfillWorkers)
	var wg sync.WaitGroup
	for i, chunk := range chunks {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, chunk []string) {
			defer wg.Done()
			defer func() { <-sem }()
			if progress != nil {
				defer progress(len(chunk))
			}
			got, err := bf.FetchMetadataBatch(ctx, chunk)
			if err != nil {
				slog.Default().Warn("incremental: fetch metadata batch", "n", len(chunk), "err", err)
				results[i] = result{transient: true}
				return
			}
			results[i] = result{msgs: got}
		}(i, chunk)
	}
	wg.Wait()

	msgs = make([]model.Message, 0, len(ids))
	fetchedIDs = make([]string, 0, len(ids))
	for i, r := range results {
		if r.transient {
			failedIDs = append(failedIDs, chunks[i]...)
		}
		for _, m := range r.msgs {
			msgs = append(msgs, m)
			fetchedIDs = append(fetchedIDs, m.GmailID)
		}
	}
	return msgs, fetchedIDs, failedIDs
}

// RecoverOutboxDraft cancels a queued send and persists its exact MIME content as
// an editable draft. A false result means sending has already claimed the item.
func (e *Engine) RecoverOutboxDraft(ctx context.Context, item model.OutboxItem) (model.OutgoingMessage, bool, error) {
	msg, err := backend.ParseOutgoingMessage(item.RFC822)
	if err != nil {
		return msg, false, err
	}
	if item.LocalDraftID != "" {
		previous, loadErr := e.Store.LocalDraft(ctx, item.LocalDraftID)
		if loadErr != nil && !errors.Is(loadErr, store.ErrNotFound) {
			return msg, false, fmt.Errorf("load outbox source draft: %w", loadErr)
		}
		if loadErr == nil {
			if previous.AccountID != item.AccountID {
				return msg, false, fmt.Errorf("recover outbox source: %w", store.ErrDraftAccountMismatch)
			}
			if strings.ReplaceAll(previous.Message.Body, "\r\n", "\n") == strings.ReplaceAll(msg.Body, "\r\n", "\n") {
				msg.QuoteHTML = previous.Message.QuoteHTML
				msg.SkipSignature = previous.Message.SkipSignature
				msg.SourceMessageID = previous.Message.SourceMessageID
			}
		}
	}
	id, ok, err := e.Store.RecoverOutboxDraft(ctx, item, msg)
	if err != nil || !ok {
		return msg, ok, err
	}
	msg.LocalDraftID = id
	msg.ThreadID = item.ThreadID
	msg.DraftID = item.DraftID
	e.publish(Change{Kind: SendStateChanged, AccountID: item.AccountID})
	e.publish(Change{Kind: MessageUpserted, AccountID: item.AccountID, GmailID: id, ThreadID: id})
	return msg, true, nil
}

// RestoreOutbox reinstates a discarded send without resetting uncertain delivery.
func (e *Engine) RestoreOutbox(ctx context.Context, item model.OutboxItem) error {
	if err := e.Store.RestoreOutbox(ctx, item); err != nil {
		return err
	}
	e.publish(Change{Kind: SendStateChanged, AccountID: item.AccountID})
	return nil
}
