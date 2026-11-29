package com.xiaohe.vpn

import org.json.JSONArray
import org.json.JSONObject
import java.util.UUID

/**
 * 一条订阅源（一个「机场」）。
 *
 * 对齐电脑版 `SubSource`（warp-client/subscribe.go）：
 *  - [id]：稳定身份。改名字/分组/地址都不会让节点「换归属」，也不会丢引用
 *    （电脑版注释：改名字/分组/URL 不孤儿化节点）。
 *  - [group]：用户自定义分组，纯元数据 —— 决定列表里的分组显示与排序，
 *    不影响连接（连接用节点名）。
 *  - URL 为空表示非 URL 导入（单节点/剪贴板），安卓这一版只做 URL 订阅，
 *    留空仅在「编辑成空」时把该源标成禁用。
 */
data class SubSource(
    val id: String = UUID.randomUUID().toString().replace("-", "").take(12),
    val name: String = "",
    /** 订阅 URL（与 [content] 二选一）。 */
    val url: String = "",
    val group: String = "",
    /** 内联进来的 Clash YAML（剪贴板 / 文件导入）。非空时直接用它，不联网拉取。 */
    val content: String = "",
    /** age 私钥（AGE-SECRET-KEY-1…）：订阅是 age 加密的配置时必须填，可留空。 */
    val ageSecret: String = "",
    /** 隐藏无效节点：测过但超时的节点不再显示（订阅卡菜单里的开关）。 */
    val hideDead: Boolean = false,
    /** 最后一次成功拉取/导入的时间（毫秒），界面显示「X 分钟前」。 */
    val updatedAt: Long = 0L,
) {
    /** 列表里显示的副标题（对齐 FlClash 配置卡第二行：只显示「远程」/「本地」）。 */
    fun subtitle(): String = if (content.isNotBlank()) "本地" else "远程"

    fun toJson(): JSONObject = JSONObject().apply {
        put("id", id)
        put("name", name)
        put("url", url)
        if (group.isNotBlank()) put("group", group)
        if (content.isNotBlank()) put("content", content)
        if (ageSecret.isNotBlank()) put("ageSecret", ageSecret)
        if (hideDead) put("hideDead", true)
        put("updatedAt", updatedAt)
    }

    companion object {
        fun from(o: JSONObject): SubSource = SubSource(
            id = o.optString("id").ifBlank { UUID.randomUUID().toString().replace("-", "").take(12) },
            name = o.optString("name"),
            url = o.optString("url"),
            group = o.optString("group"),
            content = o.optString("content"),
            ageSecret = o.optString("ageSecret"),
            hideDead = o.optBoolean("hideDead", false),
            updatedAt = o.optLong("updatedAt", 0L),
        )
    }
}

/** 订阅源列表的读写与迁移。 */
object SubSources {
    fun parse(raw: String): List<SubSource> = runCatching {
        val arr = JSONArray(raw.ifBlank { "[]" })
        (0 until arr.length()).mapNotNull { i ->
            arr.optJSONObject(i)?.let { SubSource.from(it) }
        }
    }.getOrDefault(emptyList())

    fun encode(list: List<SubSource>): String {
        val arr = JSONArray()
        list.forEach { arr.put(it.toJson()) }
        return arr.toString()
    }

    /**
     * 把旧版本的单值 `subCustomURL`（可能是多行）迁移成订阅源列表。
     *
     * 旧版本没有「名称/分组」的概念，这里按 URL 主机名自动起名，分组留空
     * （显示为「默认分组」）。只在 subSources 还是空数组时迁移一次。
     */
    fun migrate(rawSources: String, legacyURL: String): String {
        val parsed = parse(rawSources)
        if (parsed.isNotEmpty()) return rawSources
        val urls = legacyURL.split('\n', '\r', ',', ';')
            .map { it.trim() }
            .filter { it.isNotBlank() }
        if (urls.isEmpty()) return "[]"
        return encode(urls.mapIndexed { i, u -> SubSource(name = nameFromURL(u, i), url = u) })
    }

    /** 从 URL 主机名推一个默认名字（电脑版 subNameFromURL 同思路）。 */
    fun nameFromURL(url: String, index: Int = 0): String {
        val host = runCatching { java.net.URI(url).host ?: "" }.getOrDefault("")
        val base = host.removePrefix("www.")
        return if (base.isBlank()) "订阅 ${index + 1}" else base
    }

    /** 按分组排序后的列表（组内按名字）。 */
    fun sorted(list: List<SubSource>): List<SubSource> =
        list.sortedWith(compareBy({ it.group.ifBlank { "\uFFFF" } }, { it.name }))
}
