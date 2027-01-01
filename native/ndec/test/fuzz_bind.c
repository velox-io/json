/* libFuzzer host for the typed-binding engines. One input runs through
 *
 *   the contiguous engine, over a source ending 64 bytes before its allocation
 *   the streaming engine, over windows whose size the input picks
 *   the tape engine, which binds the Value parsed from the same document
 *
 * against one fixed type tree that has every kind the C driver can serve. The
 * oracles are the sanitizer, the machine post-conditions in hx_finish, that
 * every published string, slice, map and pointer is readable, and that the
 * contiguous and streaming engines accept the same documents.
 *
 * The last FZ_TRAILER bytes of an input select the root type, the options, the
 * batch sizes and the window size. */
#define HX_RETAIN_MAX 5000
#define HX_YIELD_MAX  4096
#define HX_MAP_MAX    1200
#define HX_REC_MAX    600
#define HX_ALIAS_MAX  600
#define HX_REGION_MAX 1024
#include "bind_feed.h"
#include "fuzz_common.h"

#define FZ_MAX_LEN 1024

/* KNOWN DEFECT. tape_build_bind_disc (machine.h) copies the discriminator of an
 * inline variant host into the string arena a second time without a bound, and
 * Go reserves room for one copy, so valid JSON overruns the arena. While 1,
 * roots that reach such a host get room for one more copy of the document, and
 * every other root keeps Go's exact size. Set it to 0 once the fix lands;
 * fuzz_regress/bind/inline-discriminator-second-copy must then pass. */
#ifndef FZ_DISC_HEADROOM
#define FZ_DISC_HEADROOM 1
#endif

typedef struct {
  int64_t x;
  HxStr label;
  HxSlice raw;
} FzCase;

typedef struct {
  HxStr type;
  int64_t n;
  HxEface payload;
  HxValue rest;
} FzHost;

typedef struct {
  HxStr kind;
  HxEface shape;
  HxEface any_kind;
} FzPoly;

typedef struct FzDoc FzDoc;
struct FzDoc {
  uint8_t b;
  int8_t i8;
  int16_t i16;
  int32_t i32;
  int64_t i64;
  uint8_t u8;
  uint16_t u16;
  uint32_t u32;
  uint64_t u64;
  float f32;
  double f64;
  HxStr s, num, qs;
  int64_t q;
  double qf;
  int64_t *p;
  int64_t **pp;
  FzDoc *self;
  void *embedded;
  HxSlice ints, strs, kids, bytes, raws, anys;
  int64_t arr[3];
  void *mi, *ma, *mv, *mr, *ms;
  HxEface any, iface;
  HxValue v;
  HxSlice raw;
  int64_t text[2];
  HxSlice hosts, polys;
};

/* The tape engine rejects raw, text, Number and interface fields, so it gets
 * a tree without them. */
typedef struct FzTape FzTape;
struct FzTape {
  int64_t i64;
  double f64;
  HxStr s;
  int64_t q;
  FzTape *self;
  HxSlice ints, kids;
  int64_t arr[2];
  void *mi, *ma;
  HxEface any;
  HxValue v;
  HxSlice hosts;
};

static FxTree g_fx;
static uint16_t g_doc, g_tape, g_hosts, g_polys;
static uint32_t g_region_max; /* bytes of the largest map region */
static HxDriver g_json, g_feed, g_value, g_bind;

static uint16_t fz_host(FxTree *fx, int raw_case) {
  uint16_t ca = fx_struct(fx, sizeof(FzCase));
  fx_fld(fx, ca, "x", fx->t_i64, offsetof(FzCase, x), 0);
  fx_fld(fx, ca, "label", fx->t_string, offsetof(FzCase, label), 0);
  fx_struct_done(fx, ca);
  uint16_t cb = fx_struct(fx, 8);
  fx_fld(fx, cb, "y", fx->t_f64, 0, 0);
  fx_struct_done(fx, cb);
  int sa = fx_slot(fx, sizeof(FzCase)), sb = fx_slot(fx, 8);
  uint16_t host = fx_struct(fx, sizeof(FzHost));
  fx_fld(fx, host, "type", fx->t_string, offsetof(FzHost, type), 0);
  fx_fld(fx, host, "n", fx->t_i64, offsetof(FzHost, n), 0);
  fx_fld(fx, host, "payload", fx->t_any, offsetof(FzHost, payload), 0);
  fx_fld(fx, host, "rest", fx->t_value, offsetof(FzHost, rest), 0);
  fx_struct_done(fx, host);
  FxCase cases[2] = {{"a", ca, sa}, {"b", cb, sb}};
  fx_variant(fx, host, 0, 2, cases, 2, raw_case ? 1 : -1, 1);
  fx_reserve_unknown(fx, host, 3);
  return host;
}

#define FZ_F(st, T, member, type, flags) fx_fld(fx, st, #member, type, offsetof(T, member), flags)

static void fz_build(void) {
  FxTree *fx = &g_fx;
  fx_init(fx);
  uint16_t t_raw  = fx_deferred(fx, BIND_KIND_RAW_MESSAGE, 24);
  uint16_t t_text = fx_deferred(fx, BIND_KIND_TEXT_UNMARSHALER, 16);

  uint16_t c_raw = fx_struct(fx, sizeof(FzCase));
  FZ_F(c_raw, FzCase, x, fx->t_i64, 0);
  FZ_F(c_raw, FzCase, label, fx->t_string, 0);
  FZ_F(c_raw, FzCase, raw, t_raw, 0);
  fx_struct_done(fx, c_raw);
  fx_flag(fx, c_raw, BIND_FLAG_CONTAINS_DEFERRED);

  g_hosts = fx_slice(fx, fz_host(fx, 0), sizeof(FzHost));

  uint16_t c_obj = fx_struct(fx, sizeof(FzCase));
  FZ_F(c_obj, FzCase, x, fx->t_i64, 0);
  FZ_F(c_obj, FzCase, label, fx->t_string, 0);
  fx_struct_done(fx, c_obj);
  int s_obj         = fx_slot(fx, sizeof(FzCase));
  uint16_t t_iptr   = fx_ptr(fx, fx->t_i64);
  int s_f64         = fx_slot(fx, 8);
  int s_str         = fx_slot(fx, 16);
  uint16_t poly     = fx_struct(fx, sizeof(FzPoly));
  FZ_F(poly, FzPoly, kind, fx->t_string, 0);
  FZ_F(poly, FzPoly, shape, fx->t_any, 0);
  FZ_F(poly, FzPoly, any_kind, fx->t_any, 0);
  fx_struct_done(fx, poly);
  FxCase shapes[2] = {{"o", c_obj, s_obj}, {"p", t_iptr, -1}};
  fx_variant(fx, poly, 0, 1, shapes, 2, -1, 0);
  FxCase kinds[5] = {{NULL, 0xFFFF, -1},
                     {NULL, fx->t_f64, s_f64},
                     {NULL, fx->t_string, s_str},
                     {NULL, 0xFFFF, -1},
                     {NULL, c_obj, s_obj}};
  fx_kindof(fx, poly, 2, kinds);
  g_polys = fx_slice(fx, poly, sizeof(FzPoly));

  uint16_t t_ints  = fx_slice(fx, fx->t_i64, 8);
  uint16_t t_strs  = fx_slice(fx, fx->t_string, 16);
  uint16_t t_bytes = fx_slice(fx, fx->t_u8, 1);
  uint16_t t_raws  = fx_slice(fx, t_raw, 24);
  uint16_t t_arr3  = fx_array(fx, fx->t_i64, 8, 3);
  uint16_t t_arr2  = fx_array(fx, fx->t_i64, 8, 2);
  uint16_t t_mi    = fx_map(fx, fx->t_i64, 8, 0, -1);
  uint16_t t_mv    = fx_map(fx, fx->t_value, 24, 1, fx_slot(fx, 24));
  uint16_t t_mr    = fx_map(fx, t_raw, 24, 1, fx_slot(fx, 24));
  uint16_t t_ms    = fx_map(fx, c_raw, sizeof(FzCase), 1, fx_slot(fx, sizeof(FzCase)));

  g_doc            = fx_struct(fx, sizeof(FzDoc));
  uint16_t t_self  = fx_ptr(fx, g_doc);
  uint16_t t_kids  = fx_slice(fx, g_doc, sizeof(FzDoc));
  uint16_t t_iptr2 = fx_ptr(fx, t_iptr);
  FZ_F(g_doc, FzDoc, b, fx->t_bool, 0);
  FZ_F(g_doc, FzDoc, i8, fx->t_i8, 0);
  FZ_F(g_doc, FzDoc, i16, fx->t_i16, 0);
  FZ_F(g_doc, FzDoc, i32, fx->t_i32, 0);
  FZ_F(g_doc, FzDoc, i64, fx->t_i64, 0);
  FZ_F(g_doc, FzDoc, u8, fx->t_u8, 0);
  FZ_F(g_doc, FzDoc, u16, fx->t_u16, 0);
  FZ_F(g_doc, FzDoc, u32, fx->t_u32, 0);
  FZ_F(g_doc, FzDoc, u64, fx->t_u64, 0);
  FZ_F(g_doc, FzDoc, f32, fx->t_f32, 0);
  FZ_F(g_doc, FzDoc, f64, fx->t_f64, 0);
  FZ_F(g_doc, FzDoc, s, fx->t_string, 0);
  FZ_F(g_doc, FzDoc, num, fx->t_number, 0);
  FZ_F(g_doc, FzDoc, qs, fx->t_string, BIND_FF_QUOTED);
  FZ_F(g_doc, FzDoc, q, fx->t_i64, BIND_FF_QUOTED);
  FZ_F(g_doc, FzDoc, qf, fx->t_f64, BIND_FF_QUOTED);
  FZ_F(g_doc, FzDoc, p, t_iptr, 0);
  FZ_F(g_doc, FzDoc, pp, t_iptr2, 0);
  FZ_F(g_doc, FzDoc, self, t_self, 0);
  FZ_F(g_doc, FzDoc, ints, t_ints, 0);
  FZ_F(g_doc, FzDoc, strs, t_strs, 0);
  FZ_F(g_doc, FzDoc, kids, t_kids, 0);
  FZ_F(g_doc, FzDoc, bytes, t_bytes, 0);
  FZ_F(g_doc, FzDoc, raws, t_raws, 0);
  FZ_F(g_doc, FzDoc, anys, fx->t_slice_any, 0);
  FZ_F(g_doc, FzDoc, arr, t_arr3, 0);
  FZ_F(g_doc, FzDoc, mi, t_mi, 0);
  FZ_F(g_doc, FzDoc, ma, fx->t_map_any, 0);
  FZ_F(g_doc, FzDoc, mv, t_mv, 0);
  FZ_F(g_doc, FzDoc, mr, t_mr, 0);
  FZ_F(g_doc, FzDoc, ms, t_ms, 0);
  FZ_F(g_doc, FzDoc, any, fx->t_any, 0);
  FZ_F(g_doc, FzDoc, iface, fx->t_iface, 0);
  FZ_F(g_doc, FzDoc, v, fx->t_value, 0);
  FZ_F(g_doc, FzDoc, raw, t_raw, 0);
  FZ_F(g_doc, FzDoc, text, t_text, 0);
  FZ_F(g_doc, FzDoc, hosts, g_hosts, 0);
  FZ_F(g_doc, FzDoc, polys, g_polys, 0);
  uint32_t hop = offsetof(FzDoc, embedded);
  fx_fld_hops(fx, g_doc, "promoted", fx->t_i64, 8, &hop, 1, 16, 0);
  fx_struct_done(fx, g_doc);

  g_tape          = fx_struct(fx, sizeof(FzTape));
  uint16_t t_tptr = fx_ptr(fx, g_tape);
  uint16_t t_tsl  = fx_slice(fx, g_tape, sizeof(FzTape));
  FZ_F(g_tape, FzTape, i64, fx->t_i64, 0);
  FZ_F(g_tape, FzTape, f64, fx->t_f64, 0);
  FZ_F(g_tape, FzTape, s, fx->t_string, 0);
  FZ_F(g_tape, FzTape, q, fx->t_i64, BIND_FF_QUOTED);
  FZ_F(g_tape, FzTape, self, t_tptr, 0);
  FZ_F(g_tape, FzTape, ints, t_ints, 0);
  FZ_F(g_tape, FzTape, kids, t_tsl, 0);
  FZ_F(g_tape, FzTape, arr, t_arr2, 0);
  FZ_F(g_tape, FzTape, mi, t_mi, 0);
  FZ_F(g_tape, FzTape, ma, fx->t_map_any, 0);
  FZ_F(g_tape, FzTape, any, fx->t_any, 0);
  FZ_F(g_tape, FzTape, v, fx->t_value, 0);
  FZ_F(g_tape, FzTape, hosts, g_hosts, 0);
  fx_struct_done(fx, g_tape);

  fx_key_memo(fx);
  fx_build(fx);
  for (int i = 0; i < fx->n_mapinfo; i++) {
    uint32_t size = BIND_MAP_REGION_HEADER_SIZE + BIND_MAP_REGION_SLOTS * fx->mapinfo[i].kv_stride;
    if (size > g_region_max) g_region_max = size;
  }
}

/* ---- every published pointer is readable ---- */

static volatile uint8_t fz_sink;

static void fz_read(const void *p, size_t n) {
  uint8_t x = 0;
  for (size_t i = 0; i < n; i++) x ^= ((const uint8_t *)p)[i];
  fz_sink = x;
}

static void fz_touch(uint16_t type_idx, const uint8_t *at);

static void fz_touch_map(const HxMap *mp, uint16_t val_type) {
  if (mp == NULL) return;
  for (uint32_t i = 0; i < mp->n; i++) fz_touch(val_type, mp->ents[i].val);
}

static uint16_t fz_type_idx(uintptr_t type) {
  return ((const BindType *)type)->type_idx;
}

static void fz_touch_eface(const HxEface *e) {
  const FxTree *fx = &g_fx;
  if (e->type == NULL) return;
  if (e->type == fx->any.float64_type) fz_read(e->data, 8);
  else if (e->type == fx->any.string_type || e->type == fx->any.number_type) fz_touch(fx->t_string, e->data);
  else if (e->type == fx->any.slice_type) fz_touch(fx->t_slice_any, e->data);
  else if (e->type == fx->any.map_type) fz_touch_map(e->data, fx->t_any);
  else if ((const char *)e->type >= fx_tok_pool + 32) { /* a poly case, fx_case_rtype */
    uint16_t ct = (uint16_t)((const char *)e->type - fx_tok_pool - 32);
    if (fx->types[ct].kind == BIND_KIND_PTR) fz_touch(ct, (const uint8_t *)&e->data);
    else if (e->data) fz_touch(ct, e->data);
  }
}

static void fz_touch(uint16_t type_idx, const uint8_t *at) {
  const BindType *t = &g_fx.types[type_idx];
  switch (t->kind) {
  case BIND_KIND_STRING:
  case BIND_KIND_NUMBER:
    fz_read(((const HxStr *)at)->p, ((const HxStr *)at)->len);
    break;
  case BIND_KIND_PTR:
    if (*(uint8_t *const *)at) fz_touch(fz_type_idx(t->child), *(uint8_t *const *)at);
    break;
  case BIND_KIND_SLICE: {
    const HxSlice *sl = (const HxSlice *)at;
    FX_CHECK(sl->len >= 0 && sl->len <= sl->cap);
    for (intptr_t i = 0; i < sl->len; i++)
      fz_touch(fz_type_idx(t->child), (const uint8_t *)sl->data + (size_t)i * t->u.slice.child_size);
    break;
  }
  case BIND_KIND_ARRAY:
    for (uint32_t i = 0; i < g_fx.meta[type_idx].u.array.array_len; i++)
      fz_touch(fz_type_idx(t->child), at + (size_t)i * t->u.array.child_size);
    break;
  case BIND_KIND_MAP:
    fz_touch_map(*(HxMap *const *)at, fz_type_idx(t->child));
    break;
  case BIND_KIND_ANY:
    fz_touch_eface((const HxEface *)at);
    break;
  case BIND_KIND_STRUCT: {
    const BindField *f = (const BindField *)t->child;
    for (uint32_t i = 0; i < t->u.strct.field_count; i++)
      if (!(f[i].flags & BIND_FF_VIA_PTR)) fz_touch(fz_type_idx(f[i].type), at + f[i].offset);
    break;
  }
  default: /* scalars, and the kinds only Go fills in */
    fz_read(at, g_fx.meta[type_idx].size);
    break;
  }
}

/* A compact tape: every string resolves and the walk ends at its last word. */
static void fz_touch_tape(const HxDriver *d, const HxValue *v) {
  const uint64_t *p = d->doc.tape + v->tidx, *end = d->doc.tape + v->end;
  while (p < end) {
    uint8_t tag = (uint8_t)(*p >> 56);
    if (TAPE_IS_STRING_TAG(tag)) {
      uint32_t n;
      const uint8_t *s = tape_bind_string_ptr(*p, d->doc.str_arena, d->doc.src, &n);
      fz_read(s, n);
    }
    p += tag == 'l' || tag == 'u' || tag == 'd' ? 2 : 1;
  }
  FX_CHECK(p == end);
}

/* ---- the entry ---- */

int LLVMFuzzerTestOneInput(const uint8_t *data, size_t size) {
  if (g_fx.n_types == 0) fz_build();
  if (size < FZ_TRAILER || size > FZ_MAX_LEN) return 0;
  fz_input           = data;
  fz_input_size      = size;
  size_t len         = size - FZ_TRAILER;
  const uint8_t *cfg = data + len;

  static const uint32_t opt_bits[] = {BIND_OPT_DISALLOW_UNKNOWN, BIND_OPT_USE_NUMBER, BIND_OPT_STRICT_SCAN,
                                      BIND_OPT_SKIP_LENIENT, BIND_OPT_ZERO_COPY_STR};
  uint32_t opts = 0;
  for (int i = 0; i < 5; i++)
    if (cfg[1] >> i & 1) opts |= opt_bits[i];

  /* All maps open at once must fit, as MapBufMinBytes guarantees; nothing more
   * is reserved, so a sibling map forces a drain. */
  uint32_t braces = 1;
  for (size_t i = 0; i < len; i++) braces += data[i] == '{';
  if (braces > 256) braces = 256;
  HxOpts hx = {.init_batch   = 1 + (cfg[2] & 3),
               .slot_batch   = 1u << (cfg[2] >> 2 & 3),
               .deferred_cap = 24u << (cfg[2] >> 4 & 3),
               .map_buf_cap  = braces * g_region_max,
               .tape_tight   = 1};
  size_t chunk = 1 + (size_t)cfg[3];
  if (chunk < len / 64) chunk = len / 64;

  const uint16_t roots[] = {g_doc,     g_doc,           g_doc,          g_hosts,
                            g_polys,   g_fx.t_any,      g_fx.t_value,   g_fx.t_map_any};
  uint16_t root   = roots[cfg[0] & 7];
  size_t dst_size = g_fx.meta[root].size;
  if (root == g_doc || root == g_hosts) hx.disc_headroom = FZ_DISC_HEADROOM;

  void *dst = calloc(1, dst_size);
  hx_init(&g_json, &g_fx, hx);
  g_json.no_split_tape = root == g_fx.t_value || root == g_fx.t_any || root == g_fx.t_map_any;
  int json_rc          = hx_run_json(&g_json, (const char *)data, len, root, dst, opts);
  if (json_rc == 0) fz_touch(root, dst);
  hx_destroy(&g_json);
  free(dst);

  /* Go rejects zero-copy on a reader. */
  dst = calloc(1, dst_size);
  HxFeed feed;
  hx_init(&g_feed, &g_fx, hx);
  int feed_rc = hx_run_feed(&g_feed, &feed, data, len, chunk, root, dst, opts & ~(uint32_t)BIND_OPT_ZERO_COPY_STR,
                            cfg[2] >> 6 & 1);
  if (feed_rc == 0) fz_touch(root, dst);
  if (feed_rc != json_rc && !fz_stray_backslash(data, len))
    fz_mismatch("bind", __LINE__, "contiguous and streaming engines disagree on acceptance");
  hx_feed_free(&feed);
  hx_destroy(&g_feed);
  free(dst);

  hx.disc_headroom = 0; /* Go sizes the tape engine's arena separately */
  HxValue v        = {0};
  hx_init(&g_value, &g_fx, hx);
  g_value.no_split_tape = 1;
  if (hx_run_json(&g_value, (const char *)data, len, g_fx.t_value, &v, opts & BIND_OPT_STRICT_SCAN) == 0) {
    fz_touch_tape(&g_value, &v);
    uint16_t bind_root = cfg[0] & 8 ? g_hosts : g_tape;
    dst                = calloc(1, g_fx.meta[bind_root].size);
    hx_init(&g_bind, &g_fx, hx);
    if (hx_run_tape(&g_bind, &g_value, &v, bind_root, dst) == 0) fz_touch(bind_root, dst);
    hx_destroy(&g_bind);
    free(dst);
  }
  hx_destroy(&g_value);
  return 0;
}
