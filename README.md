# agy-quota

定时显示 Antigravity CLI（`agy`）当前登录账号的 5 小时和 weekly 剩余额度，并可自动激活 Gemini 窗口。只用 Go 标准库。

```shell
go build -trimpath -o agy-quota .
./agy-quota                                   # 查询一次
./agy-quota --watch 5m                        # 每 5 分钟刷新，最短 30s，Ctrl-C 退出
./agy-quota --watch 5m --activate 07:00-23:00 # 另外在该时段自动激活 Gemini 窗口
```

- 额度来自 `agy usage --json`，需要支持该命令的 `agy`（已在 1.5.31 上验证）。
- `not started` 表示窗口还没开始计时。
- 某一轮失败时保留上次结果并显示原因，下一轮重试。
- `agy` 不在 PATH 时用 `AGY_PATH` 指定。`NO_COLOR` 关闭颜色。
- `--log 文件`（配合 `--watch`）把输出追加到文件。满 1 MiB 时改名为 `文件.1` 并覆盖上一份，最多占约 2 MiB。
- 退出码：`0` 成功，`1` 查询失败，`2` 参数错误。

## 自动激活

`--activate` 在指定的本地时段内，发现 Gemini 的 5h 或 weekly 窗口还没开始计时，就用 `gemini-4-hydrogen-low` 让 `agy` 回答一个单词，从而开始计时。

- 只激活 Gemini，不碰 Claude/GPT。每次消耗少量 Gemini 额度，并在 `agy` 里留下一条对话记录。
- 同一窗口成功发送后 5 小时内不再发，失败则 30 分钟后重试。这个记录只在内存里，重启后重新计算。
- Gemini 的 5h 或 weekly 额度为 0 时不发送，等额度恢复后再激活。
- 判断依据：剩余正好 100%，且没有重置时间，或重置时间约等于现在加整个窗口长度。这是观察所得，没有官方说明。
- 电脑睡眠时不会运行。

## 不要直接调用额度接口

Antigravity 的条款禁止在官方程序之外使用它的 OAuth token，但允许用脚本运行官方 `agy`（见 [Google 工作人员的说明](https://github.com/google-antigravity/antigravity-cli/issues/2065)）。所以这里只调用 `agy` 命令，不读取 `agy` 的登录信息。

## 安装与自启（macOS）

程序装在 `~/.local/bin/agy-quota`，登录后由 launchd 运行，配置在 `~/Library/LaunchAgents/local.agy-quota.plist`，日志在 `~/Library/Logs/agy-quota.log`（由 `--log` 写入并轮转），启动错误在 `~/Library/Logs/agy-quota.err.log`。运行时不依赖本目录，只需要 `~/.local/bin/agy`。

```shell
# 改代码后更新
go build -trimpath -o ~/.local/bin/agy-quota . && launchctl kickstart -k gui/$(id -u)/local.agy-quota

# 改 plist（时段、间隔）后重新加载
launchctl bootout gui/$(id -u)/local.agy-quota
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/local.agy-quota.plist

# 卸载
launchctl bootout gui/$(id -u)/local.agy-quota
rm ~/Library/LaunchAgents/local.agy-quota.plist ~/.local/bin/agy-quota ~/Library/Logs/agy-quota.*log*
```

## 许可证

[MIT](LICENSE)
