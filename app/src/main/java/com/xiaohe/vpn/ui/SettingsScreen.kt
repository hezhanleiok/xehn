package com.xiaohe.vpn.ui

import android.widget.Toast
import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.animation.core.tween
import androidx.compose.animation.expandVertically
import androidx.compose.animation.fadeIn
import androidx.compose.animation.fadeOut
import androidx.compose.animation.shrinkVertically
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.statusBarsPadding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.outlined.AltRoute
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.ExpandMore
import androidx.compose.material.icons.outlined.Tune
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.OutlinedTextFieldDefaults
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import com.xiaohe.vpn.AppLang
import com.xiaohe.vpn.AppSettings
import com.xiaohe.vpn.EngineBridge
import com.xiaohe.vpn.LANG_OPTIONS
import com.xiaohe.vpn.LocalNetwork
import com.xiaohe.vpn.NodeSpeedStore
import com.xiaohe.vpn.VpnGateNode
import com.xiaohe.vpn.VpnState
import com.xiaohe.vpn.countryDisplayName
import com.xiaohe.vpn.flagEmoji
import com.xiaohe.vpn.tr
import com.xiaohe.vpn.vpnGateNodeOrder
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.util.Locale

/**
 * 极简设置页：分层分组列表 + Accordion 折叠高级项 + Bottom Sheet 选择器。
 * 保留全部既有配置项与底层逻辑，清理长篇说明文案与重复入口。
 */
@Composable
fun SettingsScreen(
    state: VpnState,
    settings: AppSettings,
    onChange: (AppSettings) -> Unit,
    onClearLogs: () -> Unit,
    onPickApps: () -> Unit,
    onOpenLanShare: () -> Unit,
    onOpenMode: () -> Unit,
    onBack: () -> Unit,
) {
    val ctx = LocalContext.current
    val lang = settings.lang
    val locale = if (AppLang.isEnglish(lang)) Locale.ENGLISH else Locale.SIMPLIFIED_CHINESE

    // Psiphon 地区状态
    var regionPicker by remember { mutableStateOf(false) }
    var exitRegions by remember { mutableStateOf(emptyList<String>()) }
    var regionUpdating by remember { mutableStateOf(false) }
    var regionUpdateError by remember { mutableStateOf("") }
    var regionTouched by remember { mutableStateOf(false) }
    var regionProbing by remember { mutableStateOf(false) }
    var regionProbes by remember { mutableStateOf(mapOf<String, EngineBridge.PsiphonProbeUi>()) }
    var regionUpdateJob by remember { mutableStateOf<Job?>(null) }
    var regionProbeJob by remember { mutableStateOf<Job?>(null) }
    val regionScope = rememberCoroutineScope()

    fun updateRegions() {
        if (regionUpdating) return
        regionUpdating = true
        regionUpdateError = ""
        regionUpdateJob = regionScope.launch {
            try {
                val res = withContext(Dispatchers.IO) { EngineBridge.refreshPsiphonRegionsWithStatus(ctx) }
                exitRegions = res.regions
                regionUpdateError = if (res.ok) "" else res.error.ifBlank {
                    tr(lang, "地区列表更新失败，请查看运行日志", "Failed to update regions")
                }
            } catch (_: kotlinx.coroutines.CancellationException) {
            } finally {
                regionUpdating = false
            }
        }
    }

    fun probeRegions() {
        if (regionProbing || exitRegions.isEmpty()) return
        regionProbing = true
        regionUpdateError = ""
        regionProbes = emptyMap()
        val main = android.os.Handler(android.os.Looper.getMainLooper())
        EngineBridge.regionProbeListener = { region, ms, bps, ok, err ->
            main.post {
                regionProbes = regionProbes + (region to EngineBridge.PsiphonProbeUi(ms, bps, ok, err))
            }
        }
        regionProbeJob = regionScope.launch {
            try {
                withContext(Dispatchers.IO) {
                    EngineBridge.probePsiphonRegions(ctx, exitRegions)
                }
            } catch (_: kotlinx.coroutines.CancellationException) {
            } finally {
                EngineBridge.regionProbeListener = null
                regionProbing = false
            }
        }
    }

    LaunchedEffect(settings.psiphon, regionPicker) {
        if (!settings.psiphon) {
            exitRegions = emptyList()
            return@LaunchedEffect
        }
        exitRegions = withContext(Dispatchers.IO) { EngineBridge.psiphonRegions(ctx) }
        // 读回上次测出的地区延迟：重进页面/重启 App 后仍然显示并按它排序，
        // 不用为看结果再等一两分钟。没测过就是空表，不影响任何逻辑。
        if (regionProbes.isEmpty()) {
            val saved = withContext(Dispatchers.IO) { EngineBridge.loadRegionProbes(ctx) }
            if (saved.isNotEmpty()) regionProbes = saved
        }
        if (regionPicker && exitRegions.isEmpty() && !regionTouched) {
            regionTouched = true
            updateRegions()
        }
    }

    // OpenVPN 节点状态
    var nodePicker by remember { mutableStateOf(false) }
    var nodeVersion by remember { mutableStateOf(0) }
    var refreshing by remember { mutableStateOf(false) }
    var probing by remember { mutableStateOf(false) }
    var probeJob by remember { mutableStateOf<Job?>(null) }
    var refreshJob by remember { mutableStateOf<Job?>(null) }
    val ovpnScope = rememberCoroutineScope()
    val nodes = remember(settings.openvpn, nodeVersion) {
        if (settings.openvpn) EngineBridge.vpnGateNodes(ctx) else emptyList()
    }

    // 弹层与折叠状态
    var splitSheetOpen by remember { mutableStateOf(false) }
    var rulesSheetOpen by remember { mutableStateOf(false) }
    var clearLogsConfirm by remember { mutableStateOf(false) }
    var advancedExpanded by remember { mutableStateOf(false) }
    var routingExpanded by remember { mutableStateOf(false) }

    // 大陆路由表状态
    var cnInfo by remember { mutableStateOf<String?>(null) }
    var updatingCn by remember { mutableStateOf(false) }
    var cnActionMsg by remember { mutableStateOf("") }
    var cnActionErr by remember { mutableStateOf(false) }
    val cnScope = rememberCoroutineScope()
    LaunchedEffect(Unit) {
        cnInfo = withContext(Dispatchers.IO) { EngineBridge.cnRoutesText(ctx) }
    }

    val egressMode = when {
        settings.psiphon -> "psiphon"
        settings.openvpn -> "openvpn"
        else -> "direct"
    }

    val lanIp = LocalNetwork.ipv4(ctx)
    val listened = state.socks.ifBlank { settings.proxyListenAddr() }
    val shownAddr = if (listened.startsWith("0.0.0.0:")) {
        lanIp.ifBlank { "0.0.0.0" } + listened.removePrefix("0.0.0.0")
    } else {
        listened
    }
    val proxyActive = settings.isProxyMode || settings.localProxy || settings.proxyLan

    val splitAppsCount = remember(settings.splitApps) {
        parsePackageList(settings.splitApps).size
    }
    val splitMissingApps = settings.splitMode != "off" && splitAppsCount == 0

    Column(
        modifier = Modifier
            .fillMaxSize()
            .background(MaterialTheme.colorScheme.background)
            .statusBarsPadding()
            .navigationBarsPadding(),
    ) {
        MinimalTopBar(
            title = tr(lang, "设置", "Settings"),
            backLabel = tr(lang, "返回", "Back"),
            onBack = onBack,
        )

        Column(
            modifier = Modifier
                .fillMaxSize()
                .verticalScroll(rememberScrollState())
                .padding(horizontal = 16.dp),
        ) {
            // ---------------- 连接与路由 ----------------
            GroupHeader(tr(lang, "连接与出口", "Connection & Egress"))
            GroupedCard {
                NavSettingRow(
                    title = tr(lang, "前置模式", "Tunnel mode"),
                    value = if (settings.isSubscription) tr(lang, "订阅模式", "Subscription")
                    else "WARP",
                    valueColor = MaterialTheme.colorScheme.primary,
                    onClick = onOpenMode,
                )
                RowDivider()
                SegmentedSettingRow(
                    title = tr(lang, "接管方式", "Mode"),
                    subtitle = if (settings.isProxyMode) {
                        tr(lang, "仅开本地 SOCKS5 端口", "Local SOCKS5 only")
                    } else {
                        tr(lang, "系统 VPN 接管流量", "System VPN tunnel")
                    },
                    options = listOf(
                        "vpn" to tr(lang, "VPN 模式", "VPN"),
                        "proxy" to tr(lang, "仅代理", "Proxy"),
                    ),
                    selected = settings.mode,
                    onSelect = { onChange(settings.copy(mode = it)) },
                )
                RowDivider()
                SegmentedSettingRow(
                    title = tr(lang, "最终出口", "Egress"),
                    subtitle = if (settings.isProxyMode) {
                        tr(lang, "仅 VPN 模式可用", "VPN mode only")
                    } else {
                        ""
                    },
                    options = listOf(
                        "direct" to tr(lang, "直连", "Direct"),
                        "psiphon" to "Psiphon",
                        "openvpn" to "OpenVPN",
                    ),
                    selected = egressMode,
                    enabled = !settings.isProxyMode,
                    onSelect = { chosen ->
                        when (chosen) {
                            "psiphon" -> onChange(settings.copy(psiphon = true, openvpn = false))
                            "openvpn" -> onChange(settings.copy(psiphon = false, openvpn = true))
                            else -> onChange(settings.copy(psiphon = false, openvpn = false))
                        }
                    },
                )
                AnimatedVisibility(
                    visible = !settings.isProxyMode && (settings.psiphon || settings.openvpn),
                    enter = expandVertically(tween(220)) + fadeIn(tween(180)),
                    exit = shrinkVertically(tween(180)) + fadeOut(tween(140)),
                ) {
                    Column(Modifier.fillMaxWidth()) {
                        RowDivider()
                        if (settings.psiphon) {
                            val offered = settings.exitRegion.isEmpty() ||
                                exitRegions.isEmpty() ||
                                exitRegions.contains(settings.exitRegion)
                            NavSettingRow(
                                title = tr(lang, "出口地区", "Exit region"),
                                subtitle = if (!offered) tr(lang, "当前列表无此地区", "Not in current region list") else "",
                                value = if (settings.exitRegion.isEmpty()) {
                                    tr(lang, "自动", "Auto")
                                } else {
                                    "${flagEmoji(settings.exitRegion)} ${countryDisplayName(settings.exitRegion, locale)}"
                                },
                                valueColor = if (!offered) MaterialTheme.colorScheme.error else null,
                                onClick = { regionPicker = true },
                            )
                        } else {
                            NavSettingRow(
                                title = tr(lang, "节点与地区", "Node & region"),
                                value = openvpnSummary(settings, nodes, lang, locale),
                                onClick = { nodePicker = true },
                            )
                        }
                    }
                }
            }

            // ---------------- 分流与共享 ----------------
            GroupHeader(tr(lang, "分应用与共享", "Apps & Sharing"))
            GroupedCard {
                NavSettingRow(
                    title = tr(lang, "分应用代理", "Split tunneling"),
                    subtitle = when {
                        settings.isProxyMode -> tr(lang, "仅 VPN 模式可用", "VPN mode only")
                        splitMissingApps -> tr(lang, "尚未选择应用", "No apps selected")
                        else -> ""
                    },
                    value = when {
                        settings.isProxyMode -> tr(lang, "不可用", "Unavailable")
                        settings.splitMode == "off" -> tr(lang, "关闭", "Off")
                        settings.splitMode == "proxy" -> tr(lang, "仅代理 $splitAppsCount 个", "Proxy $splitAppsCount")
                        else -> tr(lang, "直连 $splitAppsCount 个", "Bypass $splitAppsCount")
                    },
                    valueColor = if (!settings.isProxyMode && splitMissingApps) MaterialTheme.colorScheme.error else null,
                    enabled = !settings.isProxyMode,
                    onClick = { splitSheetOpen = true },
                )
                RowDivider()
                NavSettingRow(
                    title = tr(lang, "本地代理与局域网共享", "Local proxy & LAN share"),
                    value = if (proxyActive) shownAddr else tr(lang, "关闭", "Off"),
                    valueColor = if (state.socks.isNotBlank()) MaterialTheme.colorScheme.primary else null,
                    onClick = onOpenLanShare,
                )
            }

            // ---------------- 高级选项（默认折叠） ----------------
            GroupHeader(tr(lang, "高级", "Advanced"))
            AccordionCard(
                title = tr(lang, "网络与连接参数", "Network & connection"),
                summary = "MTU ${settings.mtu}" + if (settings.ipv6) " · IPv6" else "",
                expanded = advancedExpanded,
                onToggle = { advancedExpanded = !advancedExpanded },
                icon = Icons.Outlined.Tune,
            ) {
                SwitchSettingRow(
                    title = "IPv6",
                    subtitle = tr(lang, "路由 ::/0 流量", "Route IPv6 traffic"),
                    checked = settings.ipv6,
                    onChange = { onChange(settings.copy(ipv6 = it)) },
                )
                RowDivider()
                InputSettingRow(
                    title = "MTU",
                    subtitle = tr(lang, "范围 576–1500，推荐 1280", "576–1500, 1280 recommended"),
                    value = settings.mtu.toString(),
                    onChange = { v ->
                        v.toIntOrNull()?.let { onChange(settings.copy(mtu = it.coerceIn(576, 1500))) }
                    },
                )
                RowDivider()
                InputSettingRow(
                    title = tr(lang, "自定义 DNS", "Custom DNS"),
                    subtitle = tr(lang, "逗号分隔，留空用 1.1.1.1", "Comma-separated, blank = 1.1.1.1"),
                    value = settings.dns,
                    onChange = { onChange(settings.copy(dns = it)) },
                )
                RowDivider()
                SwitchSettingRow(
                    title = tr(lang, "DNS 防泄漏", "DNS leak guard"),
                    subtitle = tr(lang, "强制 DNS 走隧道并剔除国内解析器", "Force DNS over tunnel"),
                    checked = settings.dnsGuard,
                    helpTitle = tr(lang, "DNS 防泄漏原理", "About DNS leak guard"),
                    helpText = tr(
                        lang,
                        "开启后将自动剔除常见国内公共解析器、为 DNS 添加主机路由强制进隧道，并在未开 IPv6 时拦截 ::/0 防止解析旁路。\n\n注：WARP 直连时若检测工具按 IP 归属地判定 Cloudflare 解析器为 US 而出口为 CN，属于归属地显示差异，查询本身并未出隧道。",
                        "Filters out domestic resolvers, pins DNS IPs inside the tunnel, and blocks IPv6 DNS bypasses.",
                    ),
                    helpCloseLabel = tr(lang, "知道了", "Got it"),
                    onChange = { onChange(settings.copy(dnsGuard = it)) },
                )
                RowDivider()
                InputSettingRow(
                    title = tr(lang, "连接超时（秒）", "Handshake timeout (s)"),
                    subtitle = tr(lang, "1–15 秒", "1–15 seconds"),
                    value = settings.timeoutSec.toString(),
                    onChange = { v ->
                        v.toIntOrNull()?.let { onChange(settings.copy(timeoutSec = it.coerceIn(1, 15))) }
                    },
                )
                RowDivider()
                SwitchSettingRow(
                    title = tr(lang, "健康守护", "Health guard"),
                    subtitle = tr(lang, "断流异常时自动重连", "Auto-reconnect on stall"),
                    checked = settings.healthGuard,
                    onChange = { onChange(settings.copy(healthGuard = it)) },
                )
            }

            Spacer(Modifier.height(10.dp))
            AccordionCard(
                title = tr(lang, "分流与路由规则", "Routing rules"),
                summary = rulePolicyLabel(settings.rulePolicy, lang),
                expanded = routingExpanded,
                onToggle = { routingExpanded = !routingExpanded },
                icon = Icons.AutoMirrored.Outlined.AltRoute,
            ) {
                SegmentedSettingRow(
                    title = tr(lang, "规则策略", "Policy"),
                    subtitle = rulePolicySubtitle(settings.rulePolicy, settings.mode, settings.isSubscription, lang),
                    options = listOf(
                        "global" to tr(lang, "全局", "Global"),
                        "bypass-cn" to tr(lang, "绕过大陆", "Bypass CN"),
                        "blacklist" to tr(lang, "黑名单", "Blacklist"),
                    ),
                    selected = settings.rulePolicy,
                    onSelect = {
                        onChange(settings.copy(rulePolicy = it))
                        EngineBridge.syncRules(ctx, it, settings.ruleText)
                    },
                )
                RowDivider()
                val ruleLines = settings.ruleText.lines().count { it.isNotBlank() && !it.trim().startsWith("#") }
                NavSettingRow(
                    title = tr(lang, "自定义规则", "Custom rules"),
                    value = tr(lang, "$ruleLines 条", "$ruleLines rules"),
                    onClick = { rulesSheetOpen = true },
                )
                RowDivider()
                ValueSettingRow(
                    title = tr(lang, "大陆路由表", "CN routes"),
                    value = cnInfo ?: tr(lang, "读取中…", "Loading…"),
                )
                RowDivider()
                NavSettingRow(
                    title = tr(lang, "更新路由表", "Update CN routes"),
                    subtitle = cnActionMsg,
                    value = if (updatingCn) tr(lang, "更新中…", "Updating…") else "",
                    valueColor = if (cnActionErr) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.primary,
                    enabled = !updatingCn,
                    onClick = {
                        updatingCn = true
                        cnActionMsg = ""
                        cnActionErr = false
                        cnScope.launch {
                            cnInfo = tr(lang, "更新中…", "Updating…")
                            val r = withContext(Dispatchers.IO) { EngineBridge.refreshCNRoutes(ctx) }
                            EngineBridge.note("[ui] $r")
                            cnActionMsg = r
                            cnActionErr = r.contains("失败") || r.contains("错误")
                            cnInfo = withContext(Dispatchers.IO) { EngineBridge.cnRoutesText(ctx) }
                            EngineBridge.syncRules(ctx, settings.rulePolicy, settings.ruleText)
                            updatingCn = false
                        }
                    },
                )
            }

            // ---------------- 界面与维护 ----------------
            GroupHeader(tr(lang, "界面与维护", "Appearance & Logs"))
            GroupedCard {
                SegmentedSettingRow(
                    title = tr(lang, "主题", "Theme"),
                    options = listOf(
                        "light" to tr(lang, "浅色", "Light"),
                        "dark" to tr(lang, "深色", "Dark"),
                        "auto" to tr(lang, "跟随系统", "Auto"),
                    ),
                    selected = settings.theme,
                    onSelect = { onChange(settings.copy(theme = it)) },
                )
                RowDivider()
                SegmentedSettingRow(
                    title = tr(lang, "语言 / Language", "Language"),
                    options = LANG_OPTIONS.map { (id, label) ->
                        if (id == "system") id to tr(lang, label, "System") else id to label
                    },
                    selected = settings.lang,
                    onSelect = { onChange(settings.copy(lang = it)) },
                )
                RowDivider()
                SwitchSettingRow(
                    title = tr(lang, "日志自动滚动", "Auto-scroll logs"),
                    subtitle = tr(lang, "关闭可冻结日志内容", "Pause updates for reading"),
                    checked = settings.logAutoScroll,
                    onChange = { onChange(settings.copy(logAutoScroll = it)) },
                )
                RowDivider()
                NavSettingRow(
                    title = tr(lang, "清空日志", "Clear logs"),
                    valueColor = MaterialTheme.colorScheme.error,
                    showChevron = false,
                    onClick = { clearLogsConfirm = true },
                )
            }

            Spacer(Modifier.height(28.dp))
        }
    }

    // ---------------- Bottom Sheets & Dialogs ----------------

    if (splitSheetOpen) {
        MinimalBottomSheet(
            title = tr(lang, "分应用代理", "Split tunneling"),
            onDismiss = { splitSheetOpen = false },
        ) {
            Column(modifier = Modifier.padding(horizontal = 16.dp)) {
                GroupedCard {
                    SegmentedSettingRow(
                        title = tr(lang, "模式", "Mode"),
                        options = listOf(
                            "off" to tr(lang, "关闭", "Off"),
                            "proxy" to tr(lang, "仅代理所选", "Proxy selected"),
                            "direct" to tr(lang, "所选直连", "Bypass selected"),
                        ),
                        selected = settings.splitMode,
                        onSelect = { onChange(settings.copy(splitMode = it)) },
                    )
                    RowDivider()
                    NavSettingRow(
                        title = tr(lang, "选择应用", "Select apps"),
                        value = tr(lang, "已选 $splitAppsCount 个", "$splitAppsCount selected"),
                        valueColor = if (splitMissingApps) MaterialTheme.colorScheme.error
                        else MaterialTheme.colorScheme.primary,
                        onClick = {
                            splitSheetOpen = false
                            onPickApps()
                        },
                    )
                }
            }
        }
    }

    if (rulesSheetOpen) {
        MinimalBottomSheet(
            title = tr(lang, "自定义规则", "Custom rules"),
            onDismiss = { rulesSheetOpen = false },
            actions = {
                HelpTipButton(
                    title = tr(lang, "规则语法", "Rule syntax"),
                    message = tr(
                        lang,
                        "一行一条：direct,域名 或 proxy,IP/CIDR；# 开头为注释。订阅模式与仅代理模式支持域名及 IP 规则，纯 VPN 模式按 IP/CIDR 网段执行。",
                        "One rule per line: direct,domain or proxy,IP/CIDR; # for comments. Subscription and Proxy enforce domains and IPs; VPN mode enforces IP/CIDR routes.",
                    ),
                    closeLabel = tr(lang, "知道了", "Got it"),
                )
            },
        ) {
            Column(modifier = Modifier.padding(horizontal = 16.dp)) {
                OutlinedTextField(
                    value = settings.ruleText,
                    onValueChange = {
                        onChange(settings.copy(ruleText = it))
                        EngineBridge.syncRules(ctx, settings.rulePolicy, it)
                    },
                    modifier = Modifier
                        .fillMaxWidth()
                        .heightIn(min = 160.dp, max = 300.dp),
                    placeholder = { Text("direct,example.com\nproxy,1.2.3.0/24") },
                    shape = RoundedCornerShape(AppRadius.Control),
                    colors = OutlinedTextFieldDefaults.colors(
                        unfocusedBorderColor = MaterialTheme.colorScheme.outlineVariant,
                        focusedBorderColor = MaterialTheme.colorScheme.primary,
                    ),
                    textStyle = MaterialTheme.typography.bodySmall.copy(fontFamily = FontFamily.Monospace),
                )
            }
        }
    }

    if (clearLogsConfirm) {
        AlertDialog(
            onDismissRequest = { clearLogsConfirm = false },
            title = { Text(tr(lang, "清空日志", "Clear logs")) },
            text = { Text(tr(lang, "确定清除界面日志与本地日志文件？", "Delete all runtime and saved log files?")) },
            confirmButton = {
                TextButton(onClick = {
                    clearLogsConfirm = false
                    onClearLogs()
                }) {
                    Text(tr(lang, "清空", "Clear"), color = MaterialTheme.colorScheme.error)
                }
            },
            dismissButton = {
                TextButton(onClick = { clearLogsConfirm = false }) {
                    Text(tr(lang, "取消", "Cancel"))
                }
            },
        )
    }

    if (regionPicker) {
        val liveState by EngineBridge.state.collectAsStateWithLifecycle()
        val liveUpdateNote = if (regionUpdating) {
            liveState.logs.lastOrNull {
                it.contains("[psiphon]") || it.contains("Psiphon 地区")
            }?.substringAfter("] ")?.trim().orEmpty()
        } else ""
        PsiphonRegionSheet(
            lang = lang,
            locale = locale,
            selectedRegion = settings.exitRegion,
            regions = exitRegions,
            updating = regionUpdating,
            probing = regionProbing,
            updateNote = liveUpdateNote,
            errorNote = regionUpdateError,
            probes = regionProbes,
            logs = liveState.logs,
            onProbe = { probeRegions() },
            onUpdate = { updateRegions() },
            onCancel = {
                EngineBridge.note("[ui] 已停止 Psiphon 地区刷新/测延迟")
                runCatching { EngineBridge.cancelLongTask(ctx) }
                regionUpdateJob?.cancel()
                regionProbeJob?.cancel()
                EngineBridge.regionProbeListener = null
                regionUpdating = false
                regionProbing = false
            },
            onSelect = { region ->
                onChange(settings.copy(exitRegion = region))
                regionPicker = false
            },
            onDismiss = { regionPicker = false },
        )
    }

    if (nodePicker) {
        val engineState by EngineBridge.state.collectAsStateWithLifecycle()
        val probeProgress = if (probing) {
            engineState.logs.lastOrNull { it.contains("握手测试 ") }
                ?: engineState.logs.lastOrNull { it.contains("[probe]") }
        } else null

        OpenVpnNodeSheet(
            lang = lang,
            locale = locale,
            nodes = nodes,
            selectedCountry = settings.openvpnCountry,
            selectedNodeId = settings.openvpnNodeId,
            refreshing = refreshing,
            probing = probing,
            refreshNote = if (refreshing) {
                engineState.logs.lastOrNull { it.contains("[vpngate]") }
                    ?.substringAfter("[vpngate] ")?.trim().orEmpty()
            } else "",
            progress = probeProgress?.let { line ->
                val n = line.substringAfter("握手测试 ", "").substringBefore("：", "")
                if (n.isEmpty()) line.substringAfter("[probe] ").take(42) else n
            } ?: "",
            onCancel = {
                EngineBridge.note("[ui] 已停止节点测速/刷新（已测结果保留）")
                runCatching { EngineBridge.cancelLongTask(ctx) }
                probeJob?.cancel()
                refreshJob?.cancel()
                probing = false
                refreshing = false
                nodeVersion++
            },
            onProbe = {
                if (!probing && probeJob?.isActive != true) {
                    if (EngineBridge.state.value.isBusy) {
                        val msg = tr(lang, "正在连接或断开，请完成后再测速", "Busy connecting; wait before probing")
                        EngineBridge.note("[ui] $msg")
                        Toast.makeText(ctx, msg, Toast.LENGTH_SHORT).show()
                    } else if (EngineBridge.longTaskRunning(ctx)) {
                        // 引擎侧还有任务（弹窗关掉再打开时本地状态会丢，只有引擎知道
                        // 真实情况）。这时**不能**开新一轮，也不能清零已有进度。
                        val msg = tr(lang, "已有节点刷新或测速在进行，请等它结束", "A probe is already running")
                        EngineBridge.note("[ui] $msg")
                        Toast.makeText(ctx, msg, Toast.LENGTH_SHORT).show()
                    } else {
                        probing = true
                        probeJob = ovpnScope.launch {
                            try {
                                val cc = settings.openvpnCountry
                                val pinned = settings.openvpnNodeId
                                val scopeNodes = when {
                                    pinned.isNotEmpty() -> nodes.filter { it.id == pinned }
                                    cc.isNotEmpty() -> nodes.filter { it.cc == cc }
                                    else -> nodes
                                }.sortedWith(vpnGateNodeOrder)
                                val ids = scopeNodes.map { it.id }
                                if (ids.isEmpty()) {
                                    EngineBridge.note("[ui] 没有可测的节点，请先刷新节点列表")
                                    return@launch
                                }
                                val scopeText = when {
                                    pinned.isNotEmpty() -> "当前节点"
                                    cc.isNotEmpty() -> "地区 ${countryDisplayName(cc)}"
                                    else -> "全部"
                                }
                                EngineBridge.note(
                                    "[ui] 开始测握手 + 速度：${ids.size} 个节点（$scopeText）；只握手、不建系统 VPN"
                                )
                                val results = withContext(Dispatchers.IO) {
                                    EngineBridge.testOpenVpnNodes(ctx, ids)
                                }
                                // 空结果 = 引擎拒绝（已有任务在跑）或调用失败。
                                // 这时**不能**写「本轮 0/N 个已测」—— 那行会把上一轮
                                // 的进度清零，看起来像刚测的全失败了（真机日志里
                                // 这行连刷十几次）。
                                if (results.isEmpty()) {
                                    EngineBridge.note("[ui] 本轮没有拿到结果（引擎忙或调用失败），保留上一轮进度")
                                    return@launch
                                }
                                var recorded = 0
                                results.forEach { r ->
                                    if (r.ok && r.bps > 0) {
                                        NodeSpeedStore.remember(ctx, r.id, r.bps)
                                        recorded++
                                    }
                                }
                                EngineBridge.note(
                                    "[ui] 本轮 ${results.size}/${ids.size} 个已测，" +
                                        "${results.count { it.ok }} 个能握手" +
                                        (if (recorded > 0) "，$recorded 个测到了速度" else "")
                                )
                            } catch (_: kotlinx.coroutines.CancellationException) {
                            } catch (t: Throwable) {
                                EngineBridge.note("[ui] 握手测速异常：${t.javaClass.simpleName}: ${t.message}")
                            } finally {
                                probing = false
                                nodeVersion++
                            }
                        }
                    }
                }
            },
            onRefresh = {
                if (!refreshing && refreshJob?.isActive != true) {
                    if (EngineBridge.state.value.isBusy) {
                        val msg = tr(lang, "正在连接或断开，请完成后再刷新", "Busy connecting; wait before refreshing")
                        EngineBridge.note("[ui] $msg")
                        Toast.makeText(ctx, msg, Toast.LENGTH_SHORT).show()
                    } else {
                        refreshing = true
                        refreshJob = ovpnScope.launch {
                            try {
                                val msg = withContext(Dispatchers.IO) {
                                    EngineBridge.refreshVPNGateNodes(ctx)
                                }
                                EngineBridge.note("[ui] $msg")
                            } catch (_: kotlinx.coroutines.CancellationException) {
                            } catch (t: Throwable) {
                                EngineBridge.note("[ui] 刷新节点异常：${t.javaClass.simpleName}: ${t.message}")
                            } finally {
                                refreshing = false
                                nodeVersion++
                            }
                        }
                    }
                }
            },
            onPickAuto = {
                onChange(settings.copy(openvpnCountry = "", openvpnNodeId = "", openvpnNodeLabel = ""))
                nodePicker = false
            },
            onPickCountry = { cc ->
                onChange(settings.copy(openvpnCountry = cc, openvpnNodeId = "", openvpnNodeLabel = ""))
                nodePicker = false
            },
            onPickNode = { n, slot ->
                onChange(settings.copy(openvpnCountry = n.cc, openvpnNodeId = n.id, openvpnNodeLabel = slot))
                nodePicker = false
            },
            onDismiss = { nodePicker = false },
        )
    }
}

@Composable
private fun PsiphonRegionSheet(
    lang: String,
    locale: Locale,
    selectedRegion: String,
    regions: List<String>,
    updating: Boolean,
    probing: Boolean,
    updateNote: String,
    errorNote: String,
    probes: Map<String, EngineBridge.PsiphonProbeUi>,
    logs: List<String>,
    onProbe: () -> Unit,
    onUpdate: () -> Unit,
    onCancel: () -> Unit,
    onSelect: (String) -> Unit,
    onDismiss: () -> Unit,
) {
    // 测延迟完成后**默认按延迟排序**（用户 2026-11-28 要求）。
    //
    // 只在「测延迟结束后」排序，测的过程中保持传入顺序：边测边排会让行不停
    // 跳（刚跳到第一行，下一批又把它挤下去），用户根本点不准。
    // 没测过的排中间、失败的垫底 —— 与节点列表同一口径。
    val regionsSorted = remember(regions, probes, probing) {
        if (probing || probes.isEmpty()) {
            regions
        } else {
            regions.sortedWith(
                compareBy(
                    { cc: String ->
                        val p = probes[cc]
                        when {
                            p == null -> 1
                            p.ok -> 0
                            else -> 2
                        }
                    },
                    { cc: String -> probes[cc]?.ms ?: Long.MAX_VALUE },
                    { cc: String -> cc },
                )
            )
        }
    }
    MinimalBottomSheet(
        title = tr(lang, "出口地区", "Exit region"),
        onDismiss = onDismiss,
        actions = {
            if (updating || probing) {
                TextButton(
                    onClick = onCancel,
                    contentPadding = PaddingValues(horizontal = 8.dp),
                ) {
                    Text(tr(lang, "停止", "Stop"), color = MaterialTheme.colorScheme.error)
                }
            }
            TextButton(
                onClick = onProbe,
                enabled = !probing && !updating && regions.isNotEmpty(),
                contentPadding = PaddingValues(horizontal = 8.dp),
            ) {
                // 只测延迟（用户 2026-11-28 要求）：地区列表用来选落地国家，
                // 要的是「连上之后一跳多久」，不是下载带宽。
                Text(
                    if (probing) tr(lang, "测延迟中", "Probing")
                    else tr(lang, "测延迟", "Latency")
                )
            }
            TextButton(
                onClick = onUpdate,
                enabled = !updating && !probing,
                contentPadding = PaddingValues(horizontal = 8.dp),
            ) {
                Text(if (updating) tr(lang, "更新中", "Updating") else tr(lang, "更新", "Refresh"))
            }
        },
    ) {
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 16.dp),
        ) {
            AnimatedVisibility(visible = probing || updating || errorNote.isNotEmpty() || regions.isEmpty()) {
                Row(
                    modifier = Modifier.padding(bottom = 10.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    if (probing || updating) {
                        CircularProgressIndicator(
                            modifier = Modifier.size(13.dp),
                            strokeWidth = 2.dp,
                            color = MaterialTheme.colorScheme.primary,
                        )
                        Spacer(Modifier.width(8.dp))
                    }
                    val statusText = when {
                        probing -> {
                            val line = logs.lastOrNull {
                                (it.contains("地区测延迟 ") || it.contains("地区测速 ")) && it.contains("/")
                            }.orEmpty()
                            val prog = when {
                                line.contains("地区测延迟 ") ->
                                    line.substringAfter("地区测延迟 ").substringBefore("：").trim()
                                line.contains("地区测速 ") ->
                                    line.substringAfter("地区测速 ").substringBefore("：").trim()
                                else -> ""
                            }
                            tr(lang, "测延迟中", "Probing") + if (prog.isNotEmpty()) "：$prog" else "…"
                        }
                        updating -> tr(lang, "更新中", "Refreshing") +
                            if (updateNote.isNotEmpty()) "：$updateNote" else "…"
                        errorNote.isNotEmpty() -> errorNote
                        else -> tr(lang, "暂无地区列表，请点右上角更新", "Empty list, tap Refresh")
                    }
                    Text(
                        statusText,
                        style = MaterialTheme.typography.labelMedium,
                        color = if (!updating && !probing && (errorNote.isNotEmpty() || regions.isEmpty())) {
                            MaterialTheme.colorScheme.error
                        } else {
                            MaterialTheme.colorScheme.primary
                        },
                        maxLines = 2,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
            }

            Surface(
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(max = 420.dp),
                shape = RoundedCornerShape(AppRadius.Card),
                color = MaterialTheme.colorScheme.surface,
                border = BorderStroke(0.6.dp, MaterialTheme.colorScheme.outlineVariant),
            ) {
                LazyColumn(modifier = Modifier.fillMaxWidth()) {
                    item(key = "auto") {
                        SheetRegionRow(
                            label = tr(lang, "自动选择", "Auto"),
                            code = "",
                            selected = selectedRegion.isEmpty(),
                            onClick = { onSelect("") },
                        )
                    }
                    items(regionsSorted, key = { it }) { cc ->
                        RowDivider()
                        val probe = probes[cc]
                        val extra = when {
                            probe == null -> ""
                            // 只显示延迟：地区测速不再测下载速度。
                            probe.ok -> "${probe.ms}ms"
                            else -> tr(lang, "失败", "Failed")
                        }
                        SheetRegionRow(
                            label = "${flagEmoji(cc)} ${countryDisplayName(cc, locale)}",
                            code = cc,
                            extra = extra,
                            extraError = probe != null && !probe.ok,
                            selected = cc == selectedRegion,
                            onClick = { onSelect(cc) },
                        )
                    }
                }
            }
        }
    }
}

@Composable
private fun OpenVpnNodeSheet(
    lang: String,
    locale: Locale,
    nodes: List<VpnGateNode>,
    selectedCountry: String,
    selectedNodeId: String,
    refreshing: Boolean,
    probing: Boolean,
    refreshNote: String,
    progress: String,
    onRefresh: () -> Unit,
    onProbe: () -> Unit,
    onCancel: () -> Unit,
    onPickAuto: () -> Unit,
    onPickCountry: (String) -> Unit,
    onPickNode: (VpnGateNode, String) -> Unit,
    onDismiss: () -> Unit,
) {
    var expanded by remember { mutableStateOf(selectedCountry) }
    val groups = remember(nodes) {
        nodes.groupBy { it.cc }.entries.sortedBy { e ->
            e.value.filter { it.hasProbe && it.handshakeOk && it.probeBps > 0 }.minOfOrNull { it.handshakeMs }
                ?: (999_999 + e.value.minOf { it.displayLatencyMs.takeIf { l -> l > 0 } ?: 999_999 })
        }
    }

    MinimalBottomSheet(
        title = tr(lang, "OpenVPN 节点", "OpenVPN nodes"),
        onDismiss = onDismiss,
        actions = {
            if (probing || refreshing) {
                TextButton(
                    onClick = onCancel,
                    contentPadding = PaddingValues(horizontal = 8.dp),
                ) {
                    Text(tr(lang, "停止", "Stop"), color = MaterialTheme.colorScheme.error)
                }
            }
            TextButton(
                onClick = onProbe,
                enabled = !probing && !refreshing && nodes.isNotEmpty(),
                contentPadding = PaddingValues(horizontal = 8.dp),
            ) {
                Text(if (probing) tr(lang, "测速中", "Probing") else tr(lang, "测速", "Probe"))
            }
            TextButton(
                onClick = onRefresh,
                enabled = !refreshing && !probing,
                contentPadding = PaddingValues(horizontal = 8.dp),
            ) {
                Text(if (refreshing) tr(lang, "刷新中", "Refreshing") else tr(lang, "刷新", "Refresh"))
            }
        },
    ) {
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 16.dp),
        ) {
            AnimatedVisibility(visible = probing || refreshing || nodes.isEmpty()) {
                Row(
                    modifier = Modifier.padding(bottom = 10.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    if (probing || refreshing) {
                        CircularProgressIndicator(
                            modifier = Modifier.size(13.dp),
                            strokeWidth = 2.dp,
                            color = MaterialTheme.colorScheme.primary,
                        )
                        Spacer(Modifier.width(8.dp))
                    }
                    val note = when {
                        probing -> tr(lang, "测速中", "Probing") +
                            if (progress.isNotEmpty()) "：$progress" else "…"
                        refreshing -> tr(lang, "刷新中", "Refreshing") +
                            if (refreshNote.isNotEmpty()) "：$refreshNote" else "…"
                        else -> tr(lang, "节点列表为空，请点右上角刷新", "Empty list, tap Refresh")
                    }
                    Text(
                        note,
                        style = MaterialTheme.typography.labelMedium,
                        color = if (nodes.isEmpty() && !probing && !refreshing) MaterialTheme.colorScheme.onSurfaceVariant
                        else MaterialTheme.colorScheme.primary,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
            }

            Surface(
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(max = 460.dp),
                shape = RoundedCornerShape(AppRadius.Card),
                color = MaterialTheme.colorScheme.surface,
                border = BorderStroke(0.6.dp, MaterialTheme.colorScheme.outlineVariant),
            ) {
                LazyColumn(modifier = Modifier.fillMaxWidth()) {
                    item(key = "auto") {
                        SheetRegionRow(
                            label = tr(lang, "自动选择", "Auto"),
                            code = "",
                            selected = selectedCountry.isEmpty() && selectedNodeId.isEmpty(),
                            onClick = onPickAuto,
                        )
                    }
                    groups.forEach { (cc, list) ->
                        val open = expanded == cc
                        item(key = "hdr_$cc") {
                            RowDivider()
                            val usable = list.count { it.hasProbe && it.handshakeOk && it.probeBps > 0 }
                            val probed = list.count { it.hasProbe }
                            val responded = list.count { it.latencyMs > 0 }
                            val arrowRot by animateFloatAsState(
                                targetValue = if (open) 180f else 0f,
                                animationSpec = tween(200),
                                label = "ovpnCountryArrow",
                            )
                            Row(
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .clickable { expanded = if (open) "" else cc }
                                    .padding(horizontal = 16.dp, vertical = 12.dp),
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                Text(
                                    "${flagEmoji(cc)} ${countryDisplayName(cc, locale)}",
                                    style = MaterialTheme.typography.bodyMedium,
                                    fontWeight = FontWeight.Medium,
                                    modifier = Modifier.weight(1f),
                                )
                                Text(
                                    "${list.size}" + when {
                                        probed > 0 -> " · $usable ${tr(lang, "可用", "ok")}"
                                        responded > 0 -> " · $responded ${tr(lang, "响应", "ping")}"
                                        else -> ""
                                    },
                                    style = MaterialTheme.typography.labelSmall,
                                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                                )
                                if (cc == selectedCountry && selectedNodeId.isEmpty()) {
                                    Spacer(Modifier.width(6.dp))
                                    Icon(
                                        Icons.Filled.Check,
                                        contentDescription = null,
                                        tint = MaterialTheme.colorScheme.primary,
                                        modifier = Modifier.size(16.dp),
                                    )
                                }
                                Spacer(Modifier.width(4.dp))
                                Icon(
                                    Icons.Filled.ExpandMore,
                                    contentDescription = null,
                                    tint = MaterialTheme.colorScheme.onSurfaceVariant,
                                    modifier = Modifier
                                        .size(18.dp)
                                        .graphicsLayer { rotationZ = arrowRot },
                                )
                            }
                        }
                        if (open) {
                            item(key = "auto_$cc") {
                                Column(
                                    modifier = Modifier
                                        .fillMaxWidth()
                                        .background(MaterialTheme.colorScheme.surfaceVariant.copy(alpha = 0.45f)),
                                ) {
                                    SheetRegionRow(
                                        label = tr(
                                            lang,
                                            "自动选 ${countryDisplayName(cc, locale)}",
                                            "Auto (${countryDisplayName(cc, locale)})",
                                        ),
                                        code = "",
                                        selected = cc == selectedCountry && selectedNodeId.isEmpty(),
                                        onClick = { onPickCountry(cc) },
                                    )
                                }
                            }
                            val sorted = list.sortedWith(vpnGateNodeOrder)
                            val slots = HashMap<String, Int>()
                            val numbered = sorted.map { n ->
                                val cls = classKeyOf(n.cls)
                                val next = (slots[cls] ?: 0) + 1
                                slots[cls] = next
                                n to ("$cc${classTagOf(cls)}" + next.toString().padStart(2, '0'))
                            }
                            items(numbered, key = { it.first.id }) { (n, slot) ->
                                Column(
                                    modifier = Modifier
                                        .fillMaxWidth()
                                        .background(MaterialTheme.colorScheme.surfaceVariant.copy(alpha = 0.45f)),
                                ) {
                                    OpenVpnNodeRow(
                                        slot = slot,
                                        n = n,
                                        lang = lang,
                                        selected = n.id == selectedNodeId,
                                        onClick = { onPickNode(n, slot) },
                                    )
                                }
                            }
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun SheetRegionRow(
    label: String,
    code: String,
    extra: String = "",
    extraError: Boolean = false,
    selected: Boolean = false,
    onClick: () -> Unit,
) {
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(onClick = onClick)
            .padding(horizontal = 16.dp, vertical = 12.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Text(
            label,
            style = MaterialTheme.typography.bodyMedium,
            fontWeight = if (selected) FontWeight.SemiBold else FontWeight.Normal,
            color = if (selected) MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.onSurface,
            modifier = Modifier.weight(1f),
        )
        if (extra.isNotEmpty()) {
            Text(
                extra,
                style = MaterialTheme.typography.labelSmall,
                color = if (extraError) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.primary,
            )
            Spacer(Modifier.width(8.dp))
        }
        if (code.isNotEmpty()) {
            Text(
                code,
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        if (selected) {
            Spacer(Modifier.width(6.dp))
            Icon(
                Icons.Filled.Check,
                contentDescription = null,
                tint = MaterialTheme.colorScheme.primary,
                modifier = Modifier.size(16.dp),
            )
        }
    }
}

@Composable
private fun OpenVpnNodeRow(
    slot: String,
    n: VpnGateNode,
    lang: String,
    selected: Boolean,
    onClick: () -> Unit,
) {
    val speedBps = if (n.probeBps > 0) n.probeBps else n.measuredBps
    val tail: String
    val tailColor: Color
    when {
        n.hasProbe && !n.handshakeOk -> {
            tail = tr(lang, "握手失败", "Handshake fail")
            tailColor = MaterialTheme.colorScheme.error
        }
        n.hasProbe && n.probeBps > 0 -> {
            tail = "${NodeSpeedStore.text(n.probeBps)} · ${n.handshakeMs}ms"
            tailColor = MaterialTheme.colorScheme.onSurface
        }
        n.hasProbe -> {
            tail = tr(lang, "测速失败", "Speed fail")
            tailColor = MaterialTheme.colorScheme.error
        }
        speedBps > 0 -> {
            tail = "${NodeSpeedStore.text(speedBps)} · ${tr(lang, "未测", "Untested")}"
            tailColor = MaterialTheme.colorScheme.onSurfaceVariant
        }
        else -> {
            tail = tr(lang, "未测", "Untested")
            tailColor = MaterialTheme.colorScheme.onSurfaceVariant
        }
    }

    Row(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(onClick = onClick)
            .padding(horizontal = 20.dp, vertical = 9.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Text(
            slot,
            style = MaterialTheme.typography.labelMedium,
            modifier = Modifier.weight(1f),
            maxLines = 1,
            overflow = TextOverflow.Ellipsis,
            color = when (n.cls) {
                "residential" -> Color(0xFF15803D)
                "datacenter" -> Color(0xFF92400E)
                else -> MaterialTheme.colorScheme.onSurfaceVariant
            },
        )
        Spacer(Modifier.width(8.dp))
        Text(
            tail,
            style = MaterialTheme.typography.labelSmall,
            maxLines = 1,
            textAlign = TextAlign.End,
            color = tailColor,
        )
        if (selected) {
            Spacer(Modifier.width(6.dp))
            Icon(
                Icons.Filled.Check,
                contentDescription = null,
                tint = MaterialTheme.colorScheme.primary,
                modifier = Modifier.size(15.dp),
            )
        }
    }
}

private fun openvpnSummary(
    s: AppSettings,
    nodes: List<VpnGateNode>,
    lang: String,
    locale: Locale,
): String {
    if (s.openvpnNodeId.isNotEmpty()) {
        val node = nodes.firstOrNull { it.id == s.openvpnNodeId }
        return if (node != null) slotOf(nodes, node) else s.openvpnNodeLabel.ifEmpty { s.openvpnNodeId }
    }
    if (s.openvpnCountry.isNotEmpty()) {
        return "${flagEmoji(s.openvpnCountry)} ${countryDisplayName(s.openvpnCountry, locale)}"
    }
    return if (nodes.isEmpty()) tr(lang, "待刷新", "Empty") else tr(lang, "自动 (${nodes.size})", "Auto (${nodes.size})")
}

private fun rulePolicyLabel(policy: String, lang: String): String = when (policy) {
    "bypass-cn" -> tr(lang, "绕过大陆", "Bypass CN")
    "blacklist" -> tr(lang, "黑名单", "Blacklist")
    else -> tr(lang, "全局", "Global")
}

private fun rulePolicySubtitle(policy: String, mode: String, subscription: Boolean, lang: String): String {
    val domainCapable = mode == "proxy" || subscription
    return when (policy) {
        "bypass-cn" -> if (domainCapable) tr(lang, "大陆域名与网段直连", "CN domains & IPs direct")
        else tr(lang, "大陆网段直连", "CN IPs direct")
        "blacklist" -> tr(lang, "仅规则匹配走隧道", "Matched rules only")
        else -> tr(lang, "全部流量走隧道", "All traffic via tunnel")
    }
}

private fun slotOf(nodes: List<VpnGateNode>, node: VpnGateNode): String {
    val sameClass = nodes
        .filter { it.cc.equals(node.cc, ignoreCase = true) && it.cls == node.cls }
        .sortedWith(
            compareBy(
                { if (it.hasMeasuredLatency) 0 else 1 },
                { it.latencyMs.takeIf { l -> l > 0 } ?: it.pingMs },
            )
        )
    val idx = sameClass.indexOfFirst { it.id == node.id }
    val num = if (idx >= 0) (idx + 1).toString().padStart(2, '0') else "??"
    return node.cc + classTagOf(node.cls) + num
}

private fun classKeyOf(cls: String): String = when (cls) {
    "residential", "datacenter" -> cls
    else -> "unknown"
}

private fun classTagOf(cls: String): String = when (cls) {
    "residential" -> "家宽"
    "datacenter" -> "机房"
    else -> "未分类"
}

const val LOG_TAIL = 40
