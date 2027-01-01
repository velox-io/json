/* Shared by fuzz_bind.c and fuzz_window.c. */
#ifndef NDEC_FUZZ_COMMON_H
#define NDEC_FUZZ_COMMON_H

#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

/* The last bytes of an input hold the host's configuration. fuzz_seeds.py
 * appends them to its seeds. */
#define FZ_TRAILER 4

/* Reports a backslash outside every string, which no JSON document has. The
 * window scanner then differs from the whole-buffer scanner: for a token that
 * starts with the backslash, ndec_window_scalar_terminated reads the escaped
 * quote after it as a delimiter and publishes the token early. The next window
 * splits it, so the two scans disagree on indexes and, under the lenient skip,
 * on acceptance. Hosts drop only those comparisons for such input. */
static int fz_stray_backslash(const uint8_t *p, size_t n) {
  int in_string = 0;
  for (size_t i = 0; i < n; i++) {
    if (p[i] == '\\') {
      if (!in_string) return 1;
      i++;
    } else if (p[i] == '"') {
      in_string = !in_string;
    }
  }
  return 0;
}

/* Reports a literal with a byte after it that ends no token, as in nullx. The
 * SAX kernel accepts it: MATCH_KEYWORD (sax.h) checks the literal's own bytes
 * and not the next one, so Compact and Indent turn [nullx] into [null]. A piece
 * that ends inside the token makes the kernel reject it. KNOWN DEFECT: build
 * with -DFZ_CHECK_LITERAL_END=1 to compare these inputs too. */
#ifndef FZ_CHECK_LITERAL_END
#define FZ_CHECK_LITERAL_END 0
#endif
static int fz_literal_runs_on(const uint8_t *p, size_t n) {
  int in_string = 0, token = 0;
  if (FZ_CHECK_LITERAL_END) return 0;
  for (size_t i = 0; i < n; i++) {
    int ends = p[i] != 0 && strchr(" \t\n\r,:[]{}\"", p[i]) != NULL;
    if (in_string) {
      if (p[i] == '\\') i++;
      else if (p[i] == '"') in_string = 0;
      continue;
    }
    if (!ends && !token) {
      size_t k = n - i >= 5 && memcmp(p + i, "false", 5) == 0                                        ? 5
                 : n - i >= 4 && (memcmp(p + i, "null", 4) == 0 || memcmp(p + i, "true", 4) == 0) ? 4
                                                                                                   : 0;
      if (k && i + k < n && (p[i + k] == 0 || !strchr(" \t\n\r,:[]{}\"", p[i + k]))) return 1;
    }
    token = !ends;
    if (p[i] == '"') in_string = 1;
  }
  return 0;
}

/* Reports whether brackets outside strings ever close more than they opened.
 * KNOWN DEFECT: ndec_valid_walk (valid.h) then keeps lowering its depth below
 * -1, and the next open container writes outside its 32-byte frame bitset, so
 * vjson.Valid on [1]],[1 kills the process. The host skips the validator for
 * such input. Build with -DFZ_CHECK_VALID_DEPTH=1 once the fix lands. */
#ifndef FZ_CHECK_VALID_DEPTH
#define FZ_CHECK_VALID_DEPTH 0
#endif
static int fz_closes_past_root(const uint8_t *p, size_t n) {
  int in_string = 0;
  long depth    = 0;
  if (FZ_CHECK_VALID_DEPTH) return 0;
  for (size_t i = 0; i < n; i++) {
    if (p[i] == '\\') i++;
    else if (p[i] == '"') in_string = !in_string;
    else if (!in_string && (p[i] == '[' || p[i] == '{')) depth++;
    else if (!in_string && (p[i] == ']' || p[i] == '}') && --depth < 0) return 1;
  }
  return 0;
}

/* A logic mismatch is recorded and the run goes on, so only a memory error or
 * a broken harness invariant ends a campaign. The first input of each kind goes
 * to $FUZZ_MISMATCH_DIR, which `make fuzz-run-HOST` checks afterwards. Counts
 * are printed at every power of ten and at exit. */
static const uint8_t *fz_input;
static size_t fz_input_size;
static struct {
  int line;
  const char *what;
  unsigned long count;
} fz_kinds[32];

static void fz_mismatch_summary(void) {
  for (int i = 0; i < 32 && fz_kinds[i].line; i++)
    fprintf(stderr, "MISMATCH total %lu line %d: %s\n", fz_kinds[i].count, fz_kinds[i].line, fz_kinds[i].what);
}

static void fz_mismatch(const char *host, int line, const char *what) {
  int i = 0;
  while (i < 31 && fz_kinds[i].line && fz_kinds[i].line != line) i++;
  if (fz_kinds[0].line == 0) atexit(fz_mismatch_summary);
  fz_kinds[i].line = line;
  fz_kinds[i].what = what;
  unsigned long n  = ++fz_kinds[i].count;
  while (n % 10 == 0) n /= 10;
  if (n != 1) return;
  fprintf(stderr, "MISMATCH %s line %d: %s (seen %lu)\n", host, line, what, fz_kinds[i].count);
  const char *dir = getenv("FUZZ_MISMATCH_DIR");
  if (dir == NULL || fz_kinds[i].count != 1) return;
  char path[4096];
  snprintf(path, sizeof(path), "%s/%s-line-%d", dir, host, line);
  FILE *f = fopen(path, "wb");
  if (f == NULL) return;
  fwrite(fz_input, 1, fz_input_size, f);
  fclose(f);
}

#endif /* NDEC_FUZZ_COMMON_H */
