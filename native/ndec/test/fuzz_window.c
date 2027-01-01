/* libFuzzer host for the scanners. One input runs through
 *
 *   the window scanner, fed in pieces, against the whole-buffer scanner
 *   the SAX kernel through chunkfeed.h, fed in pieces, against one push
 *   the DOM and validation entries, with buffers of exactly the stated size
 *
 * Every buffer is its own allocation, so AddressSanitizer sees the first byte
 * past each documented bound. The SAX kernel gets no source padding, because
 * its contract asks for none.
 *
 * The last FZ_TRAILER bytes of an input select the options and the piece size.
 *
 * -DFZ_CHECK_HAS_ESCAPE=1 adds an oracle for NdecStrInfo.has_escape. It is off
 * because the kernel breaks it today: see sax.h in ubsan_known.txt. */
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define NDEC_USE_VTABLE
#include "chunkfeed.h"
#undef NDEC_FN_DECL

#include "../entry/ndec.c"
#include "fuzz_common.h"

#ifndef FZ_CHECK_HAS_ESCAPE
#define FZ_CHECK_HAS_ESCAPE 0
#endif

#define FZ_MAX_LEN 4096

/* An oracle: a false condition is recorded, see fz_mismatch. */
#define FZ_CHECK(cond)                                                                                            \
  do {                                                                                                            \
    if (!(cond)) fz_mismatch("window", __LINE__, #cond);                                                          \
  } while (0)

/* A condition the host needs to go on. */
#define FZ_REQUIRE(cond)                                                                                          \
  do {                                                                                                            \
    if (!(cond)) {                                                                                                \
      fprintf(stderr, "fuzz_window: line %d: %s\n", __LINE__, #cond);                                             \
      __builtin_trap();                                                                                           \
    }                                                                                                             \
  } while (0)

static void *fz_alloc(size_t n) {
  void *p = malloc(n ? n : 1);
  FZ_REQUIRE(p != NULL);
  return p;
}

/* A copy of n bytes at p with pad bytes of 0x20 after it and nothing beyond. */
static uint8_t *fz_padded(const uint8_t *p, size_t n, size_t pad) {
  uint8_t *b = fz_alloc(n + pad);
  if (n) memcpy(b, p, n);
  memset(b + n, 0x20, pad);
  return b;
}

/* ---- window scanner ---- */

static void fz_window(const uint8_t *data, size_t len, size_t chunk, int strict) {
  uint8_t *src   = fz_padded(data, len, 64);
  uint32_t *full = fz_alloc((len + 24) * 4);
  uint32_t n_full = 0;
  int bad = strict ? ndec_scan_structurals_strict(src, len, full, &n_full, (uint32_t)len + 24)
                   : ndec_scan_structurals(src, len, full, &n_full, (uint32_t)len + 24);
  free(src);

  size_t start = 0, keep = 0;
  uint32_t seen = 0;
  int rejected  = 0;
  int compare   = !fz_stray_backslash(data, len);
  for (;;) {
    size_t take = len - start - keep < chunk ? len - start - keep : chunk;
    size_t n    = keep + take;
    NdecWindowScanCtx ctx = {.src      = fz_padded(data + start, n, 64),
                             .len      = n,
                             .capacity = (uint32_t)n + 24,
                             .is_final = start + n == len,
                             .strict   = (uint32_t)strict};
    ctx.out_indexes = fz_alloc((n + 24) * 4);
    ndec_window_scan(&ctx);
    rejected = ctx.result.status == NDEC_WINDOW_INVALID;
    if (!rejected) {
      FZ_REQUIRE(ctx.result.stable_end <= n);
      for (uint32_t i = 0; i < ctx.result.n_idx && !bad && compare; i++, seen++)
        FZ_CHECK(seen < n_full && start + ctx.out_indexes[i] == full[seen]);
    }
    free((void *)ctx.src);
    free(ctx.out_indexes);
    if (rejected || ctx.is_final) break;
    start += ctx.result.stable_end;
    keep = n - ctx.result.stable_end;
  }
  if (compare) FZ_CHECK(rejected == (bad != 0) && (bad || seen == n_full));
  free(full);
}

/* ---- SAX kernel ---- */

/* FNV-1a over the event stream. */
typedef struct {
  uint64_t hash;
} FzTrace;

static int32_t fz_event(void *ud, char tag, const uint8_t *p, size_t n) {
  uint64_t h = (((FzTrace *)ud)->hash ^ (uint8_t)tag) * 1099511628211u;
  for (size_t i = 0; i < n; i++) h = (h ^ p[i]) * 1099511628211u;
  ((FzTrace *)ud)->hash = h;
  return NDEC_PROCEED;
}
static int32_t fz_string(void *ud, char tag, NdecStrInfo s) {
#if FZ_CHECK_HAS_ESCAPE
  FZ_CHECK((s.has_escape != 0) == (s.raw.len && memchr(s.raw.ptr, '\\', s.raw.len) != NULL));
#endif
  return fz_event(ud, tag, s.raw.ptr, s.raw.len);
}
static int32_t fz_obj(void *ud) { return fz_event(ud, '{', NULL, 0); }
static int32_t fz_obj_end(void *ud) { return fz_event(ud, '}', NULL, 0); }
static int32_t fz_arr(void *ud) { return fz_event(ud, '[', NULL, 0); }
static int32_t fz_arr_end(void *ud) { return fz_event(ud, ']', NULL, 0); }
static int32_t fz_null(void *ud) { return fz_event(ud, 'n', NULL, 0); }
static int32_t fz_bool(void *ud, int v) { return fz_event(ud, v ? 't' : 'f', NULL, 0); }
static int32_t fz_key(void *ud, NdecStrInfo s) { return fz_string(ud, 'k', s); }
static int32_t fz_str(void *ud, NdecStrInfo s) { return fz_string(ud, '"', s); }
/* A number span keeps the bytes up to the next structural, and how much
 * whitespace that covers depends on where the pieces end. */
static int32_t fz_num(void *ud, NdecRawStr s) {
  while (s.len && (s.ptr[s.len - 1] == ' ' || s.ptr[s.len - 1] == '\t' || s.ptr[s.len - 1] == '\n' ||
                   s.ptr[s.len - 1] == '\r'))
    s.len--;
  return fz_event(ud, '0', s.ptr, s.len);
}

static const NdecReactor fz_reactor = {
    .begin_object = fz_obj,   .end_object = fz_obj_end, .object_field = fz_key,   .begin_array = fz_arr,
    .end_array = fz_arr_end,  .scalar_null = fz_null,   .scalar_bool = fz_bool,   .scalar_number = fz_num,
    .scalar_string = fz_str,
};

/* *early reports that the root value closed before the last piece. The kernel
 * has not seen the bytes after it then, so it cannot reject trailing data. */
static NdecChunkFeedStatus fz_sax(const uint8_t *data, size_t len, size_t chunk, FzTrace *out, int *early) {
  NdecSaxContext ctx;
  NdecChunkFeed feed;
  ndec_sax_ctx_init(&ctx, &fz_reactor, out);
  ndec_chunkfeed_init(&feed, &ctx);
  size_t start = 0, keep = 0;
  for (;;) {
    size_t take = len - start - keep < chunk ? len - start - keep : chunk;
    size_t n    = keep + take;
    int final   = start + n == len;
    uint8_t *b  = fz_padded(data + start, n, 0);
    const uint8_t *tail;
    size_t tail_len;
    NdecChunkFeedStatus st = ndec_chunkfeed_push(&feed, b, n, final, &tail, &tail_len);
    free(b);
    *early = st == NDEC_CHUNKFEED_DONE && !final;
    if (st != NDEC_CHUNKFEED_NEED_MORE || final) return st;
    start += n - tail_len;
    keep = tail_len;
  }
}

/* ---- DOM and validation entries ---- */

static void fz_entries(const uint8_t *data, size_t len, uint32_t str_mode, uint32_t strict) {
  uint8_t *src = fz_padded(data, len, 64);
  NdecDomContext c = {.src            = src,
                      .src_len        = len,
                      .str_arena      = fz_alloc(len + 64),
                      .str_arena_cap  = len + 64,
                      .structural     = fz_alloc((len + 24) * 4),
                      .structural_cap = (uint32_t)len + 24,
                      .str_mode       = str_mode,
                      .scan_strict    = strict,
                      .dom_state      = fz_alloc(sizeof(json_dom)),
                      .atof_state     = fz_alloc(sizeof(atof_ctx))};
  ndec_dom_parse_counted(&c);
  if (c.err == NDEC_DOM_ERR_TAPE_FULL) {
    c.tape     = fz_alloc((size_t)c.tape_need * 8);
    c.tape_cap = c.tape_need;
    ndec_dom_build(&c);
    if (c.err == 0) FZ_REQUIRE(c.tape_len <= c.tape_cap && c.str_used <= c.str_arena_cap);
  }
  int dom_ok = c.err == 0;
  free(c.tape);
  free(c.str_arena);
  free(c.dom_state);
  free(c.atof_state);

  NdecValidContext v = {.src = src, .src_len = len, .structural = c.structural, .structural_cap = (uint32_t)len + 24};
  if (!fz_closes_past_root(data, len)) {
    ndec_valid(&v);
    /* A strict DOM parse accepts a subset of what the validator accepts. */
    if (strict && dom_ok) FZ_CHECK(v.err == 0);
  }
  free(c.structural);
  free(src);
}

int LLVMFuzzerTestOneInput(const uint8_t *data, size_t size) {
  if (size < FZ_TRAILER || size > FZ_MAX_LEN) return 0;
  fz_input      = data;
  fz_input_size = size;
  size_t len         = size - FZ_TRAILER;
  const uint8_t *cfg = data + len;
  size_t chunk       = 1 + (size_t)cfg[3];
  if (chunk < len / 64) chunk = len / 64;

  fz_window(data, len, chunk, cfg[1] & 1);

  FzTrace whole = {1}, pieces = {1};
  int early;
  NdecChunkFeedStatus a = fz_sax(data, len, len + 1, &whole, &early);
  NdecChunkFeedStatus b = fz_sax(data, len, chunk, &pieces, &early);
  if (fz_literal_runs_on(data, len)) {
    /* a known defect, not compared */
  } else if (a == NDEC_CHUNKFEED_DONE) FZ_CHECK(b == NDEC_CHUNKFEED_DONE && whole.hash == pieces.hash);
  else FZ_CHECK(b != NDEC_CHUNKFEED_DONE || early);

  fz_entries(data, len, cfg[1] >> 1 & 1, cfg[1] >> 2 & 1);
  return 0;
}
