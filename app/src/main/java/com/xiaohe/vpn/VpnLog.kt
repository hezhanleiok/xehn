package com.xiaohe.vpn

import android.content.Context
import java.io.BufferedWriter
import java.io.File
import java.io.FileOutputStream
import java.io.OutputStreamWriter
import java.io.PrintWriter
import java.io.RandomAccessFile
import java.io.StringWriter
import java.util.ArrayDeque

/**
 * 日志落盘 + 崩溃记录。
 *
 * 为什么必须有：**闪退之后内存里的日志随进程一起消失**。2026-11-01 真机测试里
 * OpenVPN 出口第 5 次 establish 之后进程直接没了，界面上什么都看不到 ——
 * 而日志面板原来只活在 `EngineBridge._state`（内存 StateFlow）里。
 *
 * 规则（用户明确要求）：
 *  - 每写一行就落盘（flush），崩溃时最后一行也留得住；
 *  - **自动清理一律不做**：退出、重启、重连都不删；只有界面上点「清空日志」才删；
 *  - 位置固定：`filesDir/logs/vpn.log`（重装 App 才会消失）；
 *  - 未捕获的 Java/Kotlin 异常额外写一份 `crash.log`，带完整堆栈。
 *
 * 注意：这里是**日志**，任何 IO 失败都必须自己吞掉 —— 不能让写日志把主流程带崩。
 */
object VpnLog {

    private const val DIR = "logs"
    private const val NAME = "vpn.log"
    private const val CRASH_NAME = "crash.log"
    private const val MAX_LOG_BYTES = 512L * 1024L
    private const val TRIM_KEEP_BYTES = 256L * 1024L
    private const val TRIM_CHECK_EVERY = 200

    /** logcat 镜像用的 tag；抓日志：`adb logcat -s XEHN:I`。 */
    private const val LOGCAT_TAG = "XEHN"

    /**
     * 洪泛闸门（0.2.107 卡死/日志被刷掉的真凶）。
     *
     * 实测（0.2.106 真机，会话末尾 22 秒）：日志里 **106912 行**都是
     * `[mihomo] ... write ICMPv4 echo request ...`，约 5000 行/秒。
     * 每一行都要走一次 `Log.i`（binder 到 logd）+ 一次文件 `flush()`，
     * 而且两件事都在同一把 [lock] 里串行。后果有两个，用户都能直接看到：
     *
     *  1) logd 环形缓冲被 1.4 MB/s 灌满，**连接开始阶段的日志全被挤掉** ——
     *     出去一抓只有最后 20 秒，等于没有现场；
     *  2) 主线程只要调一次 `note()`（要抢同一把锁、等一次 Log.i），
     *     logd 一堵主线程就跟着堵 —— 这是「界面卡住不动但日志还在跑」的温床。
     *
     * 规则：**同一类消息（数字抹平后）每秒最多 [DUP_MAX_PER_SEC] 条，
     * 全部日志每秒最多 [RATE_MAX_PER_SEC] 条**；被丢掉的行合并成一行
     * 「省略 N 行」补进去。这样每一条**内容不同**的日志都留得住，
     * 只有纯重复行被折叠。
     */
    private const val RATE_WINDOW_MS = 1000L
    private const val RATE_MAX_PER_SEC = 200
    private const val DUP_MAX_PER_SEC = 3

    /**
     * logcat 单条消息有长度上限（约 4 KB），超了会被静默截断。
     * 我们的日志单行一般几十字节，只有崩溃堆栈会超，那种按块切开。
     */
    private const val LOG_CHUNK = 3000

    private val lock = Any()
    private var writer: BufferedWriter? = null
    private var cachedFile: File? = null
    private var cachedDir: File? = null
    private var writesSinceCheck = 0

    // ---- 洪泛闸门的窗口状态（全部在 lock 里访问）----
    private var winStart = 0L
    private var winKept = 0
    private var winDropped = 0
    private val dupCount = HashMap<String, Int>()

    /** 日志文件（给界面显示路径用）。 */
    fun file(ctx: Context): File {
        val app = ctx.applicationContext
        val d = cachedDir ?: File(app.filesDir, DIR).apply { mkdirs() }.also { cachedDir = it }
        return cachedFile ?: File(d, NAME).also { cachedFile = it }
    }

    /** 崩溃堆栈单独一份，方便只看崩溃。 */
    fun crashFile(ctx: Context): File = File(file(ctx).parentFile ?: ctx.filesDir, CRASH_NAME)

    /** 追加一行并立刻 flush。线程安全（Go 的多个 goroutine 会同时写）。 */
    fun append(ctx: Context, line: String) = appendInternal(ctx, line, urgent = false)

    /**
     * 不走闸门、一定落盘（崩溃/退出标记用）。
     *
     * 崩溃现场只有一次，被限流丢掉就永远没了，所以这条路必须绕过闸门。
     */
    fun appendUrgent(ctx: Context, line: String) = appendInternal(ctx, line, urgent = true)

    private fun appendInternal(ctx: Context, line: String, urgent: Boolean) {
        synchronized(lock) {
            var summary: String? = null
            if (!urgent) {
                val now = android.os.SystemClock.elapsedRealtime()
                if (winStart == 0L) winStart = now
                if (now - winStart >= RATE_WINDOW_MS) {
                    if (winDropped > 0) {
                        summary = "[log] 上一秒省略 $winDropped 行（限流：同类 " +
                            "$DUP_MAX_PER_SEC 行/秒、总量 $RATE_MAX_PER_SEC 行/秒）"
                    }
                    winStart = now
                    winKept = 0
                    winDropped = 0
                    dupCount.clear()
                }
                val key = fingerprint(line)
                val seen = (dupCount[key] ?: 0) + 1
                if (seen > DUP_MAX_PER_SEC || winKept >= RATE_MAX_PER_SEC) {
                    winDropped++
                    return
                }
                dupCount[key] = seen
                winKept++
            }
            summary?.let { writeLineLocked(ctx, it) }
            writeLineLocked(ctx, line)
        }
    }

    /** 一次「镜像 logcat + 写文件 + flush」，必须在 [lock] 里调用。 */
    private fun writeLineLocked(ctx: Context, line: String) {
        // 先镜像到 logcat：这台机器上 adb 读不到应用私有目录
        // （设备无 root、release 包不是 debuggable，`run-as` 直接拒绝），
        // logcat 是**唯一**能让调试者直接抓取日志的通道。
        // 放在写文件之前：即使后面文件 IO 失败，logcat 里也已经有了。
        mirrorToLogcat(line)
        try {
            if (++writesSinceCheck >= TRIM_CHECK_EVERY) {
                writesSinceCheck = 0
                trimIfTooLargeLocked(ctx)
            }
            val w = writer ?: openLocked(ctx)
            w.write(line)
            w.newLine()
            w.flush()
        } catch (_: Throwable) {
            // 写日志失败不能影响连接本身；关掉句柄等下次重开。
            closeLocked()
        }
    }

    /**
     * 判断「这是不是同一类消息」：把数字抹平、只取前 64 个字符。
     *
     * 目的只是把 `... id 35675 seq 1` / `... id 35676 seq 1` 这种逐包换数字的
     * 行归成一类；不同内容的日志仍然各有各的 key，不会被互相挤掉。
     */
    private fun fingerprint(line: String): String {
        if (line.length <= 48) return line
        val sb = StringBuilder(72)
        var digitRun = 0
        for (c in line) {
            if (c.isDigit()) {
                if (digitRun == 0) sb.append('#')
                digitRun++
            } else {
                digitRun = 0
                sb.append(c)
            }
            if (sb.length >= 64) break
        }
        return sb.toString()
    }

    /**
     * 把一行日志同时写进 logcat（`adb logcat -s XEHN:I` 就能抓到）。
     *
     * 为什么需要：设备没有 root、release 包不是 debuggable，`run-as` 报
     * "package not debuggable"，`/data/data/<pkg>/files/logs/vpn.log` 读不到 ——
     * 而用户每次都要手工点「分享日志」再把文件导出来，来回一轮就是几分钟。
     * 镜像到 logcat 之后调试者可以直接 `adb logcat` 落盘、按时间对齐。
     *
     * 边界：logcat 只是**旁路**，文件仍然是权威来源（行序、全量都在那里）。
     * 这里任何失败都吞掉，绝不能因为打日志把连接带崩。
     */
    private fun mirrorToLogcat(line: String) {
        try {
            if (line.length <= LOG_CHUNK) {
                android.util.Log.i(LOGCAT_TAG, line)
            } else {
                // 超长按块切：logcat 单条上限约 4 KB，超了会被截断而不是报错。
                var i = 0
                while (i < line.length) {
                    val end = (i + LOG_CHUNK).coerceAtMost(line.length)
                    android.util.Log.i(LOGCAT_TAG, line.substring(i, end))
                    i = end
                }
            }
        } catch (_: Throwable) {
        }
    }

    /** 读末尾若干行（进程启动时把历史灌回界面）。 */
    fun readLast(ctx: Context, maxLines: Int): List<String> {
        val f = file(ctx)
        if (!f.isFile || maxLines <= 0) return emptyList()
        val ring = ArrayDeque<String>(maxLines)
        return try {
            f.bufferedReader(Charsets.UTF_8).useLines { seq ->
                for (line in seq) {
                    if (ring.size >= maxLines) ring.removeFirst()
                    ring.addLast(line)
                }
            }
            ring.toList()
        } catch (_: Throwable) {
            emptyList()
        }
    }

    /** 最后一行（用来判断上次是不是正常退出）。 */
    fun lastLine(ctx: Context): String? = readLast(ctx, 1).lastOrNull()

    /**
     * 整个日志文件（分享/导出用）。
     *
     * 界面只保留最近 [EngineBridge.LOG_KEEP] 行，但排查问题时开头那几十行往往
     * 才是关键 —— 文件是逐行 flush 的全量，导出就该读它。
     * 读失败（没有文件/被清空）返回空串，由调用方兜底，不抛。
     */
    fun readAll(ctx: Context): String = try {
        val f = file(ctx)
        if (!f.isFile) {
            ""
        } else {
            val len = f.length()
            if (len <= MAX_LOG_BYTES) {
                f.readText()
            } else {
                RandomAccessFile(f, "r").use { raf ->
                    val start = (len - MAX_LOG_BYTES).coerceAtLeast(0L)
                    raf.seek(start)
                    if (start > 0L) raf.readLine()
                    val rem = (len - raf.filePointer).coerceAtLeast(0L).toInt()
                    val buf = ByteArray(rem)
                    raf.readFully(buf)
                    String(buf, Charsets.UTF_8)
                }
            }
        }
    } catch (_: Throwable) {
        ""
    }

    /** 只在用户手动清空时调用：关句柄 + 删文件 + 删崩溃记录。 */
    fun clear(ctx: Context) {
        synchronized(lock) {
            closeLocked()
            try {
                file(ctx).delete()
                crashFile(ctx).delete()
            } catch (_: Throwable) {
            }
        }
    }

    /** 崩溃时用：不吞异常本身的输出，只额外落一份带堆栈的记录。 */
    fun appendCrash(ctx: Context, text: String) {
        appendUrgent(ctx, text)
        try {
            crashFile(ctx).appendText(text + "\n")
        } catch (_: Throwable) {
        }
    }

    private fun openLocked(ctx: Context): BufferedWriter {
        trimIfTooLargeLocked(ctx)
        val w = BufferedWriter(
            OutputStreamWriter(FileOutputStream(file(ctx), true), Charsets.UTF_8)
        )
        writer = w
        return w
    }

    private fun trimIfTooLargeLocked(ctx: Context) {
        val f = file(ctx)
        if (!f.isFile || f.length() <= MAX_LOG_BYTES) return
        closeLocked()
        runCatching {
            val len = f.length()
            val start = (len - TRIM_KEEP_BYTES).coerceAtLeast(0L)
            val tailBytes = RandomAccessFile(f, "r").use { raf ->
                raf.seek(start)
                if (start > 0L) raf.readLine()
                val rem = (len - raf.filePointer).coerceAtLeast(0L).toInt()
                ByteArray(rem).also { raf.readFully(it) }
            }
            val tmp = File(f.parentFile, "$NAME.tmp")
            FileOutputStream(tmp, false).use { it.write(tailBytes) }
            if (!tmp.renameTo(f)) {
                f.writeBytes(tailBytes)
                tmp.delete()
            }
        }
    }

    private fun closeLocked() {
        try {
            writer?.close()
        } catch (_: Throwable) {
        }
        writer = null
    }
}

/**
 * 未捕获异常兜底：先把堆栈写进日志文件，再交给系统原来的处理器。
 *
 * 装在 MainActivity 和 WarpVpnService 两处（谁先起来谁装，重复调用无害）：
 * 只装在 Activity 上的话，「只有前台服务在跑」的场景就漏了。
 *
 * 说清楚边界：**这里只能抓 Java/Kotlin 层**。如果是 Go 那侧的原生崩溃
 * （SIGSEGV/abort），这个处理器不会执行 —— 那种情况能留下的证据就是
 * 崩溃前最后一行日志，以及 `adb logcat` 里的 tombstone。
 */
object CrashGuard {

    @Volatile
    private var installed = false

    fun install(ctx: Context) {
        if (installed) return
        installed = true
        val app = ctx.applicationContext
        val prev = Thread.getDefaultUncaughtExceptionHandler()
        Thread.setDefaultUncaughtExceptionHandler { t, e ->
            try {
                val sw = StringWriter()
                e.printStackTrace(PrintWriter(sw))
                VpnLog.appendCrash(
                    app,
                    "[crash] 线程 ${t.name} 未捕获异常：${e.javaClass.name}: ${e.message}\n$sw",
                )
            } catch (_: Throwable) {
            }
            if (prev != null) {
                prev.uncaughtException(t, e)
            } else {
                android.os.Process.killProcess(android.os.Process.myPid())
                kotlin.system.exitProcess(10)
            }
        }
    }

    /**
     * 启动标记 + 「上次没正常结束」判定。
     *
     * 闪退是静默的：用户在界面上只能看到「日志回到空白」。所以每次启动时对比
     * 上一份日志的最后一行 —— 没有 [shutdown] 标记就说明上次是被崩溃/系统杀掉的，
     * 直接把这件事写进日志，不用用户自己去猜。
     */
    fun markStart(ctx: Context, tag: String) {
        val last = VpnLog.lastLine(ctx)
        VpnLog.append(ctx, "[app] $tag 启动 ${BuildConfig.VERSION_NAME}(${BuildConfig.VERSION_CODE})")
        logLastExit(ctx)
        if (last != null && !last.contains(SHUTDOWN_MARK)) {
            VpnLog.append(
                ctx,
                "[app] 上次进程没有正常结束（崩溃或被系统杀掉），最后一行是：$last",
            )
        }
    }

    /**
     * 上一次进程到底是怎么没的。
     *
     * 这条比我们自己猜有用得多：Android 11+ 的 `ApplicationExitInfo` 会直接给出
     * 原因 —— 内存不足被 LMK 杀掉 / Java 崩溃 / **原生崩溃（带 tombstone 摘要）** /
     * ANR / 用户强杀。闪退最怕的就是「不知道是哪一种」，有了这个就不用猜。
     */
    private fun logLastExit(ctx: Context) {
        if (android.os.Build.VERSION.SDK_INT < 30) return
        try {
            val am = ctx.getSystemService(Context.ACTIVITY_SERVICE) as android.app.ActivityManager
            // 方法名容易记错：是 getHistoricalProcessExitReasons(包名, pid, 条数)，
            // pid=0 表示本包全部进程；返回按时间倒序，第一条就是上一次退出。
            val last = am.getHistoricalProcessExitReasons(ctx.packageName, 0, 5)
                .firstOrNull() ?: return
            val reason = when (last.reason) {
                android.app.ApplicationExitInfo.REASON_CRASH -> "Java 崩溃"
                android.app.ApplicationExitInfo.REASON_CRASH_NATIVE -> "原生崩溃（Native）"
                android.app.ApplicationExitInfo.REASON_ANR -> "ANR 无响应"
                android.app.ApplicationExitInfo.REASON_LOW_MEMORY -> "系统内存不足被杀（LMK）"
                android.app.ApplicationExitInfo.REASON_EXIT_SELF -> "自己退出（exit）"
                android.app.ApplicationExitInfo.REASON_USER_REQUESTED -> "用户/系统强制停止"
                else -> "其它（reason=${last.reason}）"
            }
            VpnLog.append(
                ctx,
                "[app] 上次退出原因：$reason（${java.util.Date(last.timestamp)}，" +
                    "importance=${last.importance}，desc=${last.description}）",
            )
            // 原生崩溃才可能带 tombstone 摘要：只取前若干行，够看崩在哪个库/函数。
            if (last.reason == android.app.ApplicationExitInfo.REASON_CRASH_NATIVE) {
                val trace = last.traceInputStream
                if (trace != null) {
                    val text = trace.bufferedReader().use { r ->
                        val sb = StringBuilder()
                        val buf = CharArray(4096)
                        while (sb.length < 4000) {
                            val n = r.read(buf)
                            if (n <= 0) break
                            sb.append(buf, 0, n)
                        }
                        sb.toString()
                    }
                    if (text.isNotBlank()) {
                        VpnLog.appendCrash(ctx, "[crash] 上次原生崩溃的 tombstone 摘要：\n$text")
                    }
                }
            }
        } catch (_: Throwable) {
            // 拿不到就算了：这是诊断信息，不能影响启动。
        }
    }

    const val SHUTDOWN_MARK = "[app] 正常退出"
}
