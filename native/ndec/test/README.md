# bind 测试调试说明

## 构建与运行

```bash
make -C native/ndec test
make -C native/ndec bind-debug
make -C native/ndec bind-debug BIND_ASAN=1

./build/bind_debug dual_view xxx.json   # 场景名 + JSON 文件（不传文件则读 stdin）
```

场景：`struct`、`value`、`value_ta`、`vfield`、`dual_view`。

## 命令行 lldb

```bash
lldb native/ndec/build/bind_debug
(lldb) breakpoint set -f bind.h -l 791     # 断在 phase2_walk
(lldb) run dual_view /tmp/debug-ndec-input.json
(lldb) frame variable depth
(lldb) gui
```

## 调试提示

- `-DVJ_DEBUG` 已开：`vj_fprintf_stderr` 日志打到 stderr；`VJ_DEBUG_TAPE_BIND_GUARD` 在「输入 yield 出现在 tape bind 内」等不变量破坏时直接 `__builtin_trap`
- ASan 变体配合环境变量 `ASAN_OPTIONS=detect_leaks=0`（Run config 里加）。
- 机器对 arena 无边界检查，越界只靠 ASan 或 trap 守卫暴露。

## 内存安全检查

以下目标不需要 Criterion：

```bash
make -C native/ndec test-asan                       # 六个 C 测试套件，外加 vlib lookup 与 ftoa，ASan
make -C native/ndec test-ubsan                      # UBSan；出现 ubsan_known.txt 之外的位置即失败
make -C native/ndec fuzz-native FUZZ_SECONDS=600    # libFuzzer + ASan，window 与 bind 两个入口各跑一轮
make -C native/ndec guard-page                      # 已提交的 blob，缓冲区紧贴不可访问页
make -C native/ndec stack-audit                     # 两个架构已提交 blob 的最坏栈深，只需 llvm-objdump
```

- `fuzz-native` 需要带 libFuzzer 运行时的 clang，Apple clang 没有。
- 内存错误立即终止 fuzz；逻辑不一致只计数，输入存到 `build/fuzz/mismatch-*`，跑满时间后目标以失败退出。
- `fuzz_regress/` 存放曾经失败的输入，每轮都作为种子。
- 已知缺陷各有一个编译开关（见 `Makefile` 中 `fuzz-build` 的注释）。修复合入后打开开关，并删除对应的跳过逻辑。
- `GUARDPAGE_BASE64=1` 强制运行 base64 越界读测试；修复后的 encvm blob 合入前它会失败。
