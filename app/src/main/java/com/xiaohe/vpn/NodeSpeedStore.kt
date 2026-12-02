package com.xiaohe.vpn

import android.content.Context

/**
 * OpenVPN（VPN Gate）中继的**实测出口速度**记忆。
 *
 * 逐条照搬电脑版 `warp-client/vpngate.go` 的 `vpngate-speeds.json`：
 *
 *  - 只认「这台设备自己量到的」吞吐，不采信节点自报的 Speed 列 ——
 *    自报值跟实际能跑的速度没有可验证的关系；
 *  - **6 小时过期**（电脑版 vpnGateSpeedTTL）：VPN Gate 是志愿者线路，
 *    速度按小时在变，隔天的「快」没有任何参考价值；
 *  - 只影响排序（快 → 未测 → 慢），**不排除**任何节点；
 *  - 慢的也照样记下来：排序需要知道「它慢」，而不是当它没测过 ——
 *    电脑版正是靠这一点，才没让「上次成功」那一个慢节点永远顶在最前面。
 *
 * 为什么先放在 Kotlin 侧而不是 Go 引擎里：引擎要新增字段/方法就必须重跑
 * gomobile 重新打 `app/libs/engine.aar`（这台机器上没有 Go/NDK），而候选排序
 * 本来就在 Kotlin（`pickOpenVPNCandidates`）。等引擎下次重建时，这套规则应该
 * 整体搬进 `engine/warp/vpngate.go`（电脑版就放在那里）。
 */
/**
 * OpenVPN 节点的**真实握手延迟**记忆（不是列表里那个 TCP 连接时间）。
 *
 * 2026-11-01 用户实测反馈：列表显示 193~214ms 的三个美国节点全部连不上
 * （两个控制通道无响应、一个握手成功却不转发）。那个「延迟」是同域名 TCP
 * 连接耗时，和节点能不能握手没有关系。真正的判据只有一次 OpenVPN 握手。
 *
 * 存的是 `ms|ok|at`；有效期 6 小时（跟速度记忆一致），但**跳过**死节点的窗口
 * 只有 30 分钟 —— 测一次就 6 小时不许再试太狠了，节点是会活的。
 */
object NodeProbeStore {

    private const val FILE = "node-probes"
    private const val TTL_MS = 6 * 60 * 60 * 1000L
    /** 实测握手失败的节点，在这段时间内直接跳过（不进候选）。 */
    const val DEAD_SKIP_MS = 30 * 60 * 1000L

    /**
     * 存储键里必须带**链路类型**。
     *
     * 2026-11-29 真机：WARP 模式测完 25 个韩国节点，切到订阅模式再测同样 25 个，
     * 界面上还显示上一轮 WARP 的数字。原因是记录只按 node id 存，而两轮结果
     * 是**两条不同链路**量出来的：
     *
     *	WARP 模式     客户端 → WARP 上游（masque） → 韩国节点
     *	订阅模式      客户端 → 订阅前置（SG-vless） → 韩国节点
     *
     * 同一节点在两者的吞吐差一个数量级（日志：kr-14.54.110.94 在 WARP 下
     * ≈239 KB/s、在订阅前置下 ≈129 KB/s；而有的节点反过来）。混存的结果是
     * 「列表里的速度和你实际要走的链路对不上」—— 用户据此挑「最快的那个」，
     * 挑到的却是另一条链路里的最快。
     *
     * 所以键改成 `链路|ip:port`，两种模式各存各的：
     *  - 排序只在同一链路内比较（同链路的数据才可比）；
     *  - 界面显示当前链路的那一份，不再串味。
     */
    fun keyOf(subMode: Boolean, nodeId: String): String =
        (if (subMode) "sub|" else "warp|") + nodeId

    /**
     * 一条探测记录：[ms] 握手耗时（失败时是超时时间，只用于展示），[ok] 是否握手成功，
     * [bps] 是**这一次探测**测到的下载速度（0 = 握手成功但没测出速度）。
     *
     * bps 必须跟着握手结果一起存：界面要显示「速度 · 延迟」，而 NodeSpeedStore 里
     * 那份是「上一次连上它时」的出口速度（可能已经 6 小时了）。两者混用会出现
     * 「这次测速失败，却拿旧速度配新延迟」这种自相矛盾的行。
     */
    data class Probe(val ms: Int, val ok: Boolean, val bps: Long = 0, val at: Long = 0)

    /**
     * 读**当前链路**的探测结果。
     *
     * [subMode] 必须和调用方实际所处的模式一致：WARP 模式与订阅模式的记录
     * 存在不同的键下（见 [keyOf]），混读会让列表显示另一条链路的速度。
     */
    fun snapshot(ctx: Context, subMode: Boolean): Map<String, Probe> {
        val now = System.currentTimeMillis()
        val prefix = if (subMode) "sub|" else "warp|"
        val prefs = ctx.getSharedPreferences(FILE, Context.MODE_PRIVATE)
        val out = HashMap<String, Probe>(prefs.all.size)
        for ((rawKey, raw) in prefs.all) {
            // 老记录（0.2.87 及以前）没有链路前缀：它们是在「当时的模式」下量的，
            // 但当时没记下是哪种。按 WARP 处理 —— 它是默认模式，且历史上绝大多数
            // 测试都在 WARP 模式下做过。订阅模式下会读不到，等于「未测」，
            // 这比张冠李戴安全。
            val key = when {
                rawKey.startsWith("sub|") || rawKey.startsWith("warp|") -> rawKey
                else -> "warp|" + rawKey
            }
            if (!key.startsWith(prefix)) continue
            val p = parse(raw) ?: continue
            if (now - p.at < TTL_MS) out[key.removePrefix(prefix)] = p
        }
        return out
    }

    /**
     * 清空**当前链路**的探测记录，返回清掉多少条（0.2.100）。
     *
     * 什么时候调：刷新节点列表成功之后。
     *
     * 为什么必须清：这些记录是**按节点 id** 存盘的，而刷新出来的还是同一批
     * 节点（id 由 ip:port 组成，VPN Gate 的节点集合变化很慢）。于是刷新之后
     * 旧的延迟/速度又被贴回列表上 —— 用户看到的是「刷新了，但每个国家还是
     * 上一轮的延迟和速度」，排序也仍然按旧数据。
     *
     * 用户的预期是「刷新 = 重新来过」：延迟要清、排序回到默认。
     * 真机反馈（2026-12-02）：两种模式、两种出口都复现。
     */
    fun clear(ctx: Context, subMode: Boolean): Int {
        val prefix = if (subMode) "sub|" else "warp|"
        val prefs = ctx.getSharedPreferences(FILE, Context.MODE_PRIVATE)
        val ed = prefs.edit()
        var n = 0
        for (k in prefs.all.keys) {
            // 老记录没有链路前缀，按 WARP 处理（与 snapshot 同一套规则）。
            val key = if (k.startsWith("sub|") || k.startsWith("warp|")) k else "warp|$k"
            if (!key.startsWith(prefix)) continue
            ed.remove(k)
            n++
        }
        if (n > 0) ed.apply()
        return n
    }

    /** 记一批探测结果（引擎返回什么就记什么）。 */
    fun rememberAll(ctx: Context, subMode: Boolean, results: List<Pair<String, Probe>>) {
        if (results.isEmpty()) return
        val now = System.currentTimeMillis()
        val prefs = ctx.getSharedPreferences(FILE, Context.MODE_PRIVATE)
        val ed = prefs.edit()
        for ((k, raw) in prefs.all) {
            val p = parse(raw)
            if (p == null || now - p.at >= TTL_MS) ed.remove(k)
        }
        for ((id, p) in results) {
            if (id.isEmpty()) continue
            ed.putString(keyOf(subMode, id), "${p.ms}|${if (p.ok) 1 else 0}|${p.bps}|${p.at}")
        }
        ed.apply()
    }

    /**
     * 这个节点是否「刚测出握手失败」（只看当前链路）。
     *
     * 只有 30 分钟内的失败才算数：握手失败可能是节点临时抽风或上游抖动，
     * 记 6 小时等于永久拉黑一批本来会好的节点。
     */
    fun isDead(ctx: Context, subMode: Boolean, id: String): Boolean {
        val p = snapshot(ctx, subMode)[id] ?: return false
        return !p.ok && System.currentTimeMillis() - p.at < DEAD_SKIP_MS
    }

    private fun parse(raw: Any?): Probe? {
        val s = raw as? String ?: return null
        val parts = s.split('|')
        // 旧格式是 "ms|ok|at"（3 段），没有速度；读到就按 bps=0 处理，
        // 这样升级后老记录不会整批作废，只是那一行显示「测速失败」。
        val ms = parts.getOrNull(0)?.toIntOrNull() ?: return null
        val ok = parts.getOrNull(1) == "1"
        return when (parts.size) {
            3 -> {
                val at = parts[2].toLongOrNull() ?: return null
                if (at <= 0) return null
                Probe(ms, ok, 0, at)
            }
            else -> {
                if (parts.size != 4) return null
                val bps = parts[2].toLongOrNull() ?: 0
                val at = parts[3].toLongOrNull() ?: return null
                if (at <= 0) return null
                Probe(ms, ok, if (bps > 0) bps else 0, at)
            }
        }
    }
}

object NodeSpeedStore {

    private const val FILE = "node-speeds"

    /** 有效期：与电脑版 `vpnGateSpeedTTL` 一致。 */
    private const val TTL_MS = 6 * 60 * 60 * 1000L

    /**
     * 速度地板（同时也是「快/慢」分档线）。
     *
     * 电脑版是 150 KB/s，但手机上的 VPN Gate 家宽节点实测普遍在 50–100 KB/s：
     * 照搬 150 会让**每一个节点都被判成慢**，于是排序里所有实测过的节点都垫在
     * 「未测」后面 —— 用户选「日本自动」，系统就一路去赌没测过的节点，实测下来
     * 只有 0.x 兆（2026-11-03 真机日志：TH 71 KB/s、JP 58 KB/s）。
     *
     * 100 KB/s（约 0.8 Mbps）作为分档线后：过了线的进「快」档、会被优先复用；
     * 没过的记为「慢」档，下次排序排在未测节点之后 —— 探索与利用才都成立。
     * 连接时的换点地板用的是同一个数（WarpVpnService.OPENVPN_MIN_BPS）。
     */
    const val MIN_BPS = 100L * 1024

    /** 实测够快。 */
    const val TIER_FAST = 0

    /** 没测过 / 测不出（0）：排在快与慢之间，给新候选一个机会。 */
    const val TIER_UNTESTED = 1

    /** 实测低于地板：永远排在未测的候选后面。 */
    const val TIER_SLOW = 2

    /** 按实测吞吐分档（电脑版 `vpnGateSpeedTier`）。 */
    fun tier(bps: Long): Int = when {
        bps <= 0 -> TIER_UNTESTED
        bps >= MIN_BPS -> TIER_FAST
        else -> TIER_SLOW
    }

    /** 当前有效的实测速度（节点 id → bps）。过期项读时就丢掉。 */
    fun snapshot(ctx: Context): Map<String, Long> {
        val now = System.currentTimeMillis()
        val prefs = ctx.getSharedPreferences(FILE, Context.MODE_PRIVATE)
        val out = HashMap<String, Long>(prefs.all.size)
        for ((id, raw) in prefs.all) {
            val e = parse(raw)
            if (e != null && now - e.second < TTL_MS) out[id] = e.first
        }
        return out
    }

    /** 记一次实测。写的时候顺手清掉过期项（电脑版也是「写时清理」）。 */
    fun remember(ctx: Context, id: String, bps: Long) {
        if (id.isEmpty() || bps <= 0) return
        val now = System.currentTimeMillis()
        val prefs = ctx.getSharedPreferences(FILE, Context.MODE_PRIVATE)
        val ed = prefs.edit()
        for ((k, raw) in prefs.all) {
            val e = parse(raw)
            if (e == null || now - e.second >= TTL_MS) ed.remove(k)
        }
        ed.putString(id, "$bps|$now")
        ed.apply()
    }

    /**
     * 清空「上一次连上它时的出口速度」记忆，返回清掉多少条（0.2.100）。
     *
     * 与 NodeProbeStore.clear 同时调用（刷新节点列表之后）：这份记忆参与
     * **排序**（快/慢分档），不清的话刷新完仍然按旧速度排序，与「刷新 = 重新
     * 来过」的预期相反。
     */
    fun clear(ctx: Context): Int {
        val prefs = ctx.getSharedPreferences(FILE, Context.MODE_PRIVATE)
        val n = prefs.all.size
        if (n > 0) prefs.edit().clear().apply()
        return n
    }

    /** 「≈1.2 MB/s」/「≈14 KB/s」，给日志用。 */
    fun text(bps: Long): String = when {
        bps <= 0 -> "未测"
        bps >= 1024L * 1024 -> String.format(java.util.Locale.US, "≈%.1f MB/s", bps / 1048576.0)
        else -> "≈${bps / 1024} KB/s"
    }

    /** 存的是 "bps|毫秒时间戳"。解析失败一律当没有（坏数据不该让排序崩）。 */
    private fun parse(raw: Any?): Pair<Long, Long>? {
        val s = raw as? String ?: return null
        val i = s.indexOf('|')
        if (i <= 0) return null
        val bps = s.substring(0, i).toLongOrNull() ?: return null
        val at = s.substring(i + 1).toLongOrNull() ?: return null
        if (bps <= 0 || at <= 0) return null
        return bps to at
    }
}
