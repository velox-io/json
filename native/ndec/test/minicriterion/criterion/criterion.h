/* The subset of Criterion the native tests use, for hosts where Criterion is
 * missing or its runner deadlocks (observed with 2.4.3 on macOS 27) and for
 * sanitizer builds. Each test runs in its own forked child, so a sanitizer
 * abort or a trap fails one test and the rest still run. Arguments: an
 * optional substring filter over "suite/name". */
#ifndef MINI_CRITERION_H
#define MINI_CRITERION_H

#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/wait.h>
#include <unistd.h>

typedef struct McTest {
  const char *suite;
  const char *name;
  void (*run)(void);
  void (*init)(void);
  void (*fini)(void);
  bool disabled;
  struct McTest *next;
} McTest;

static McTest *mc_head;
static McTest **mc_tail = &mc_head;
static int mc_failed;

static void mc_register(McTest *t) {
  *mc_tail = t;
  mc_tail  = &t->next;
}

#define Test(suite_, name_, ...)                                                                                  \
  static void suite_##_##name_##_run(void);                                                                       \
  static McTest suite_##_##name_##_test = {                                                                       \
      .suite = #suite_, .name = #name_, .run = suite_##_##name_##_run, ##__VA_ARGS__};                            \
  __attribute__((constructor)) static void suite_##_##name_##_reg(void) {                                         \
    mc_register(&suite_##_##name_##_test);                                                                        \
  }                                                                                                               \
  static void suite_##_##name_##_run(void)

#define MC_CHECK(fatal_, cond_, text_, ...)                                                                       \
  do {                                                                                                            \
    if (!(cond_)) {                                                                                               \
      fprintf(stderr, "%s:%d: %s ", __FILE__, __LINE__, text_);                                                   \
      fprintf(stderr, "" __VA_ARGS__);                                                                            \
      fputc('\n', stderr);                                                                                        \
      mc_failed = 1;                                                                                              \
      if (fatal_) _exit(1);                                                                                       \
    }                                                                                                             \
  } while (0)

#define cr_assert(c, ...)            MC_CHECK(1, c, #c, __VA_ARGS__)
#define cr_assert_eq(a, b, ...)      MC_CHECK(1, (a) == (b), #a " == " #b, __VA_ARGS__)
#define cr_assert_neq(a, b, ...)     MC_CHECK(1, (a) != (b), #a " != " #b, __VA_ARGS__)
#define cr_assert_lt(a, b, ...)      MC_CHECK(1, (a) < (b), #a " < " #b, __VA_ARGS__)
#define cr_assert_leq(a, b, ...)     MC_CHECK(1, (a) <= (b), #a " <= " #b, __VA_ARGS__)
#define cr_assert_geq(a, b, ...)     MC_CHECK(1, (a) >= (b), #a " >= " #b, __VA_ARGS__)
#define cr_assert_null(a, ...)       MC_CHECK(1, (a) == NULL, #a " == NULL", __VA_ARGS__)
#define cr_assert_not_null(a, ...)   MC_CHECK(1, (a) != NULL, #a " != NULL", __VA_ARGS__)
#define cr_assert_arr_eq(a, b, n, ...) MC_CHECK(1, memcmp(a, b, n) == 0, #a " equals " #b, __VA_ARGS__)
#define cr_assert_fail(...)          MC_CHECK(1, 0, "failure:", __VA_ARGS__)
#define cr_expect(c, ...)            MC_CHECK(0, c, #c, __VA_ARGS__)
#define cr_expect_eq(a, b, ...)      MC_CHECK(0, (a) == (b), #a " == " #b, __VA_ARGS__)
#define cr_expect_neq(a, b, ...)     MC_CHECK(0, (a) != (b), #a " != " #b, __VA_ARGS__)
#define cr_expect_str_eq(a, b, ...)  MC_CHECK(0, strcmp(a, b) == 0, #a " equals " #b, __VA_ARGS__)

int main(int argc, char **argv) {
  int total = 0, failed = 0;
  setvbuf(stdout, NULL, _IOLBF, 0);
  for (McTest *t = mc_head; t; t = t->next) {
    char id[256];
    snprintf(id, sizeof(id), "%s/%s", t->suite, t->name);
    if (argc > 1 && !strstr(id, argv[1])) continue;
    if (t->disabled) {
      printf("SKIP %s (disabled in source)\n", id);
      continue;
    }
    total++;
    fflush(NULL);
    pid_t pid = fork();
    if (pid < 0) {
      perror("fork");
      return 2;
    }
    if (pid == 0) {
      if (t->init) t->init();
      t->run();
      if (t->fini) t->fini();
      fflush(NULL);
      _exit(mc_failed);
    }
    int st;
    if (waitpid(pid, &st, 0) != pid) {
      perror("waitpid");
      return 2;
    }
    if (st != 0) {
      failed++;
      printf("FAIL %s (%s %d)\n", id, WIFSIGNALED(st) ? "signal" : "exit",
             WIFSIGNALED(st) ? WTERMSIG(st) : WEXITSTATUS(st));
    }
  }
  printf("%s: tested %d, passed %d, failed %d\n", argv[0], total, total - failed, failed);
  return failed != 0 || total == 0;
}

#endif /* MINI_CRITERION_H */
