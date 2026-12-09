# 文档索引

> 先读哪个取决于你要做什么。**不知道从哪开始，就读 `CHANGELOG.md` 的第 1 节
> 「按症状检索」** —— 它是整份文档的地图。

---

## 我想……

### 查一个「以前修过、现在又出现」的问题

→ **[`CHANGELOG.md`](CHANGELOG.md)**

第 1 节是症状 → 版本号的对照表。第 5 节列了**反复被误报、其实不是缺陷**的现象，
先看那里，能省掉一轮白工。

### 改代码前先搞懂为什么这么写

→ **[`ENGINEERING-NOTES.md`](ENGINEERING-NOTES.md)**

最该读的三节：

| 节 | 内容 |
|---|---|
| 1 | 内存与句柄 —— 为什么轮询路径里禁止 `new http.Client{}` |
| 2 | DNS —— 三层结构、什么算泄漏、什么不算 |
| 4 | 系统代理生命周期 + **4.4 清理清单**（哪条退出路径撤哪一层）+ **4.5 wintun 网卡** |

### 需要一份可回滚的性能参照点

→ **[`BASELINE.md`](BASELINE.md)**

1.1.35 的完整快照：提交、哈希、句柄/内存/CPU 基线、已知限制。
**标了「已知限制」的四条不是缺陷，别修。**

### 看某个版本当时怎么跟用户解释的

→ **`../release/release-notes-*.md`**

面向用户的措辞，含症状描述和实测数据。**1.1.37 起有独立说明**（13 份，覆盖到 1.1.51）；
1.1.49 / 1.1.50 是过渡版本，没有单独写，内容并入 `CHANGELOG.md`。

### 找 2026-10 的架构决策依据

→ **[`history/`](history/)**

| 文件 | 内容 |
|---|---|
| `PSIPHON_ARCHITECTURE_AUDIT.md` | 为什么 Psiphon 做成独立进程 + SOCKS 出口，而不是新 transport |
| `PSIPHON_INTEGRATION_ARCHITECTURE_AUDIT.md` | 接入点选在 `proxies` 段交界处的原因 |
| `PSIPHON_IMPLEMENTATION_READINESS.md` | 实施前的就绪度评估 |
| `PSIPHON_ISSUE_LANES_AND_PLAN.md` | 问题归因分轨（数据/配置层 vs 代码层），避免把环境问题当代码改 |
| `HEALTH_AUDIT_REPORT.md` | 健康检查/修复机制的归属模型与故障注入结论 |
| `XEHN_ISSUE_AUDIT_AND_PLAN_2026-11-08.md` | 2026-11 的只读排查与方案设计 |

> 2026-11-16 的性能分析报告（13 MB，26 万行自动采样数据）**不在仓库里** ——
> 它是生成物，进 git 会让每次 clone 多背 13 MB。需要时从开发者本地
> `D:\tmp\xehn-docs-archive\` 取。

`history/releases/` 是 1.0.5–1.1.35 的发布说明存档（46 份），从仓库根目录
`release/` 搬进来的。

### 排查吞吐问题

→ **[`triage-3hop-throughput.md`](triage-3hop-throughput.md)**

三跳链路（AWG → Psiphon → 出口）的吞吐归因方法。

### 写博客 / 对外说明

→ **`blog/`**

`xehn-changelog.html`、`xehn-usage.html` 和配套截图。

---

## 文档之间的约定

1. **`CHANGELOG.md` 是唯一的历史索引。** 新版本只往这里加一节，不要在别处再建一份
   版本列表 —— 两份必然走岔。
2. **改机器状态的代码，必须在 `ENGINEERING-NOTES.md` 4.4 的表里有一行。**
   包括「谁撤它」。加代码不加表 = 下一个人不知道要撤。
3. **被推翻的旧结论要标注，不要删。** 例如 9.1 里「不要用固定名字」那条，
   现在是「已推翻，别再改回去」—— 删掉的话，下一个人会照着旧逻辑再犯一次。
4. **实测数据要带取证方式。** 「ECS 是 `104.28.x.x`」比「没泄漏」有用得多，
   因为后者无法复核。

---

## 不在本仓库的文档

| 文档 | 位置 |
|---|---|
| `pitfalls.md`（逐条踩坑记录） | `D:\xehn-android\docs\` |
| Android 引擎判据 | 同上 |

Windows 客户端和 Android 引擎是**两个独立仓库**，踩坑记录统一放在 Android 那边。
