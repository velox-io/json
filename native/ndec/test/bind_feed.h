/* bind_feed.h drives the streaming bind engine from C, reproducing
 * decode/bind/feed.go: fill, mountWindow, serveInput and checkTrailing.
 *
 * Every buffer a window replaces is allocated at the exact size the engine is
 * promised and freed at once, so an access past the bound or through a pointer
 * kept from the previous window is a sanitizer report. String arenas are the
 * exception: retired generations stay readable by contract (BindStrProv). */
#ifndef NDEC_BIND_FEED_H
#define NDEC_BIND_FEED_H

#include "bind_driver.h"

typedef struct HxFeed {
  const uint8_t *data;
  size_t len;
  size_t pos;   /* bytes of data already read */
  size_t chunk; /* bytes per read */
  int saw_eof;
  int final;
  int amortize; /* grow the arenas threefold as Go does, instead of exactly */

  uint8_t *win; /* n bytes plus 64 of 0x20 */
  uint32_t n;
  uint64_t base;
  uint32_t *idx; /* n + 24 slots, the scanner's stated need */
  NdecWindowScan scan;
  uint8_t *raw;
  uint64_t *tape;
} HxFeed;

/* Drop the first cut window bytes and read one chunk after the rest. The read
 * that meets EOF does not assert finality; the next one does. */
static void hx_feed_fill(HxFeed *f, uint32_t cut) {
  uint32_t keep = f->n - cut;
  size_t take   = f->len - f->pos < f->chunk ? f->len - f->pos : f->chunk;
  if (f->saw_eof) f->final = 1;
  if (take == 0) f->saw_eof = 1;
  uint8_t *win = malloc(keep + take + 64);
  FX_CHECK(win != NULL);
  if (keep) memcpy(win, f->win + cut, keep);
  if (take) memcpy(win + keep, f->data + f->pos, take);
  memset(win + keep + take, 0x20, 64);
  free(f->win);
  f->win = win;
  f->n   = keep + (uint32_t)take;
  f->pos += take;
  f->base += cut;
}

/* Returns nonzero when the window scanner rejects the window. */
static int hx_feed_mount(HxDriver *d, HxFeed *f) {
  NdecBindMachine *m = d->m;
  uint32_t n         = f->n;

  size_t used = m->c.str_used, need = used + n + 64;
  if (d->opts.disc_headroom && need < 2 * (f->base + n) + 64) need = 2 * (f->base + n) + 64;
  if (d->str_cap < need) {
    /* The provenance table holds BIND_STR_PROV_MAX generations. The last one
     * covers the rest of the document. */
    if (f->amortize) need *= 3;
    if (m->str_prov_count == BIND_STR_PROV_MAX - 1) need += 4 * f->len;
    uint8_t *grown = hx_alloc(d, need);
    if (d->str_arena) {
      FX_CHECK(m->str_prov_count < BIND_STR_PROV_MAX);
      memcpy(grown, d->str_arena, used);
      m->str_prov[m->str_prov_count++] =
          (BindStrProv){d->str_arena, (uint32_t)m->b.alloc.str_gen_start, (uint32_t)used};
    }
    d->str_arena = grown;
    d->str_cap   = need;
  }
  m->b.alloc.str_arena     = d->str_arena;
  m->b.alloc.str_arena_cap = d->str_cap;

  need = m->b.alloc.tape_used + 2 * (size_t)n + 64;
  if (m->b.alloc.tape_arena_cap < need) {
    if (f->amortize) need *= 3;
    uint64_t *grown = calloc(need, 8);
    FX_CHECK(grown != NULL);
    if (f->tape) memcpy(grown, f->tape, m->b.alloc.tape_used * 8);
    free(f->tape);
    f->tape                     = grown;
    m->b.alloc.tape_arena       = grown;
    m->b.alloc.tape_arena_cap   = need;
  }

  free(f->idx);
  f->idx = malloc(((size_t)n + 24) * 4);
  FX_CHECK(f->idx != NULL);
  m->b.alloc.structural     = f->idx;
  m->b.alloc.structural_cap = n + 24;
  f->scan = (m->b.ctx.opt_flags & BIND_OPT_STRICT_SCAN)
                ? ndec_scan_window_strict(f->win, n, f->idx, n + 24, f->final)
                : ndec_scan_window(f->win, n, f->idx, n + 24, f->final);
  if (f->scan.status == NDEC_WINDOW_INVALID) return 1;

  m->b.ctx.src         = f->win;
  m->b.ctx.src_len     = n;
  m->window_base       = f->base;
  m->window_final      = (uint8_t)f->final;
  m->window_stable_end = f->scan.stable_end;
  if (m->raw_used + n > m->raw_cap || f->raw == NULL) {
    uint8_t *grown = malloc((size_t)m->raw_used + n + 1);
    FX_CHECK(grown != NULL);
    if (m->raw_used) memcpy(grown, f->raw, m->raw_used);
    free(f->raw);
    f->raw       = grown;
    m->raw_arena = grown;
    m->raw_cap   = m->raw_used + n;
  }
  m->cursor.idx     = f->idx;
  m->cursor_end.idx = f->idx + f->scan.n_idx;
  return 0;
}

/* Window offset of the first byte the binder has not consumed. */
static uint32_t hx_feed_unconsumed(const HxDriver *d, const HxFeed *f) {
  uint32_t off = *d->m->cursor.idx;
  return off < f->scan.stable_end ? off : f->scan.stable_end;
}

static int hx_feed_trailing(const HxDriver *d, const HxFeed *f) {
  for (size_t i = f->base + hx_feed_unconsumed(d, f); i < f->len; i++) {
    uint8_t c = f->data[i];
    if (c != ' ' && c != '\t' && c != '\n' && c != '\r') return 1;
  }
  return 0;
}

static int hx_feed_drive(HxDriver *d, HxFeed *f) {
  NdecBindMachine *m = d->m;
  hx_feed_fill(f, 0);
  if (hx_feed_mount(d, f)) return 1;
  for (;;) {
    ndec_bind_parse_stream((void *)m);
    hx_trace_yield(d);
    switch (m->b.yield.pending_action) {
    case BIND_YIELD_NONE:
      return hx_feed_trailing(d, f) ? 1 : hx_finish(d);
    case BIND_YIELD_ERROR:
      return hx_fail(d);
    case BIND_YIELD_INPUT:
      /* The engine must not ask again once it has seen the final window. */
      FX_CHECK(!f->final);
      hx_drain_records(d);
      hx_feed_fill(f, hx_feed_unconsumed(d, f));
      if (hx_feed_mount(d, f)) return 1;
      break;
    default:
      hx_serve_yield(d);
      break;
    }
  }
}

/* Parse data through windows of chunk bytes plus the relocated tail. Returns 0
 * on success. The window buffers live until hx_feed_free. */
static int hx_run_feed(HxDriver *d, HxFeed *f, const uint8_t *data, size_t len, size_t chunk, uint16_t root_type,
                       void *root_dst, uint32_t opt_flags, int amortize) {
  hx_reset_run(d);
  hx_seed_ctx(d);
  NdecBindMachine *m   = d->m;
  m->b.ctx.root_type   = root_type;
  m->b.ctx.root_dst    = (uint8_t *)root_dst;
  m->b.ctx.opt_flags   = opt_flags;
  m->b.alloc.value_doc = d->fx->has_value ? (void *)&d->doc : NULL;
  m->c.phase           = BIND_PHASE_ROOT;
  d->str_arena         = NULL;
  d->str_cap           = 0;
  *f = (HxFeed){.data = data, .len = len, .chunk = chunk, .amortize = amortize};
  return hx_feed_drive(d, f);
}

static void hx_feed_free(HxFeed *f) {
  free(f->win);
  free(f->idx);
  free(f->raw);
  free(f->tape);
}

#endif /* NDEC_BIND_FEED_H */
