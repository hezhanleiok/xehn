package com.xiaohe.vpn.ui

import android.content.ClipboardManager
import android.content.Context
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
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
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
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
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.CheckCircle
import androidx.compose.material.icons.filled.ContentPaste
import androidx.compose.material.icons.filled.Delete
import androidx.compose.material.icons.filled.Description
import androidx.compose.material.icons.filled.Edit
import androidx.compose.material.icons.filled.ExpandMore
import androidx.compose.material.icons.filled.MoreVert
import androidx.compose.material.icons.filled.NetworkCheck
import androidx.compose.material.icons.filled.QrCodeScanner
import androidx.compose.material.icons.filled.Refresh
import androidx.compose.material.icons.filled.VisibilityOff
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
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
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import com.journeyapps.barcodescanner.ScanContract
import com.journeyapps.barcodescanner.ScanOptions
import com.xiaohe.vpn.AppSettings
import com.xiaohe.vpn.EngineBridge
import com.xiaohe.vpn.SubSource
import com.xiaohe.vpn.SubSources
import com.xiaohe.vpn.tr
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import org.json.JSONObject
import java.util.concurrent.TimeUnit

/**
 * 「模式」页：顶层模式滑动切换 + 订阅管理 + 可折叠节点列表。
 */
@Composable
fun ModeScreen(
    settings: AppSettings,
    onChange: (AppSettings) -> Unit,
    onBack: () -> Unit,
) {
    val ctx = LocalContext.current
    val scope = rememberCoroutineScope()
    val lang = settings.lang

    var sources by remember { mutableStateOf(SubSources.parse(settings.subSources)) }
    var nodeJson by remember { mutableStateOf("[]") }
    var testing by remember { mutableStateOf(false) }
    var busyNote by remember { mutableStateOf("") }
    var importSheetOpen by remember { mutableStateOf(false) }
    var manualOpen by remember { mutableStateOf(false) }
    var editing by remember { mutableStateOf<SubSource?>(null) }
    var collapsed by remember { mutableStateOf(setOf<String>()) }

    val activeIds = remember(settings.subActiveIds) {
        settings.subActiveIds.split(',').map { it.trim() }.filter { it.isNotEmpty() }.toSet()
    }

    fun saveSources(list: List<SubSource>) {
        sources = list
        onChange(settings.copy(subSources = SubSources.encode(list)))
    }

    fun reloadNodes() {
        nodeJson = EngineBridge.subNodeList(ctx)
    }

    suspend fun pollNodesWhileTesting() {
        while (testing) {
            delay(400)
            val json = withContext(Dispatchers.IO) { runCatching { EngineBridge.subNodeList(ctx) } }
                .getOrDefault(nodeJson)
            if (json != nodeJson) nodeJson = json
            EngineBridge.state.value.logs.lastOrNull { it.startsWith("测延迟 ") }
                ?.let { busyNote = it }
        }
    }

    fun refreshAll(withDelay: Boolean) {
        if (testing) return
        testing = true
        busyNote = if (withDelay) {
            tr(lang, "刷新订阅并测延迟…", "Refreshing & testing…")
        } else {
            tr(lang, "刷新订阅…", "Refreshing…")
        }
        scope.launch {
            val tick = launch { pollNodesWhileTesting() }
            val changed = withContext(Dispatchers.IO) {
                runCatching { EngineBridge.prepareSubNodesNow(ctx) }
                if (withDelay) EngineBridge.testSubNodeDelays(ctx) else ""
            }
            tick.cancel()
            testing = false
            busyNote = ""
            if (withDelay && changed.isNotBlank()) {
                val o = runCatching { JSONObject(changed) }.getOrNull()
                if (o != null && !o.optBoolean("ok")) {
                    EngineBridge.note("[ui] 测延迟失败：${o.optString("error")}")
                }
            }
            val now = System.currentTimeMillis()
            saveSources(sources.map { it.copy(updatedAt = now) })
            reloadNodes()
        }
    }

    fun runDelayTest() {
        if (testing) return
        testing = true
        busyNote = tr(lang, "并发测延迟…", "Testing latency…")
        scope.launch {
            val tick = launch { pollNodesWhileTesting() }
            val r = withContext(Dispatchers.IO) { EngineBridge.testSubNodeDelays(ctx) }
            tick.cancel()
            testing = false
            busyNote = ""
            val o = runCatching { JSONObject(r) }.getOrNull()
            if (o != null && !o.optBoolean("ok")) {
                EngineBridge.note("[ui] 测延迟失败：${o.optString("error")}")
            }
            reloadNodes()
        }
    }

    fun importText(text: String, nameHint: String) {
        val trimmed = text.trim()
        if (trimmed.isEmpty()) {
            EngineBridge.note("[ui] 剪贴板/扫码内容为空")
            return
        }
        val isURL = trimmed.startsWith("http://") || trimmed.startsWith("https://")
        val src = if (isURL) {
            SubSource(
                name = SubSources.nameFromURL(trimmed),
                url = trimmed,
                updatedAt = System.currentTimeMillis(),
            )
        } else {
            SubSource(name = nameHint, content = trimmed, updatedAt = System.currentTimeMillis())
        }
        saveSources(sources + src)
        EngineBridge.note("[ui] 已添加订阅「${src.name}」，开始拉取节点…")
        scope.launch {
            busyNote = tr(lang, "拉取订阅中…", "Fetching…")
            withContext(Dispatchers.IO) { runCatching { EngineBridge.prepareSubNodesNow(ctx) } }
            busyNote = ""
            reloadNodes()
        }
    }

    fun toggleActive(id: String) {
        val next = if (id in activeIds) activeIds - id else activeIds + id
        onChange(settings.copy(subActiveIds = next.joinToString(","), subActive = next.firstOrNull() ?: ""))
    }

    val scanLauncher = rememberLauncherForActivityResult(ScanContract()) { result ->
        val text = result.contents
        if (!text.isNullOrBlank()) importText(text, tr(lang, "扫码订阅", "QR import"))
    }
    val fileLauncher = rememberLauncherForActivityResult(ActivityResultContracts.OpenDocument()) { uri ->
        if (uri == null) return@rememberLauncherForActivityResult
        scope.launch {
            val text = withContext(Dispatchers.IO) {
                runCatching {
                    ctx.contentResolver.openInputStream(uri)?.bufferedReader()?.use { it.readText() }
                        .orEmpty()
                }.getOrDefault("")
            }
            if (text.isBlank()) {
                EngineBridge.note("[ui] 文件读取失败或为空")
            } else {
                val name = runCatching {
                    ctx.contentResolver.query(uri, null, null, null, null)?.use { c ->
                        val i = c.getColumnIndex(android.provider.OpenableColumns.DISPLAY_NAME)
                        if (i >= 0 && c.moveToFirst()) c.getString(i) else null
                    }
                }.getOrNull() ?: tr(lang, "本地订阅", "Local")
                importText(text, name.removeSuffix(".yaml").removeSuffix(".yml").removeSuffix(".txt"))
            }
        }
    }

    LaunchedEffect(settings.subSources) {
        sources = SubSources.parse(settings.subSources)
        reloadNodes()
    }

    Column(
        modifier = Modifier
            .fillMaxSize()
            .background(MaterialTheme.colorScheme.background)
            .statusBarsPadding()
            .navigationBarsPadding(),
    ) {
        MinimalTopBar(
            title = tr(lang, "模式", "Mode"),
            backLabel = tr(lang, "返回", "Back"),
            onBack = onBack,
        )

        Column(
            modifier = Modifier
                .fillMaxSize()
                .verticalScroll(rememberScrollState())
                .padding(horizontal = 16.dp),
        ) {
            Spacer(Modifier.height(6.dp))
            SlidingSegmentedControl(
                options = listOf(
                    "warp" to tr(lang, "WARP 模式", "WARP"),
                    "subscription" to tr(lang, "订阅模式", "Subscription"),
                ),
                selected = if (settings.isSubscription) "subscription" else "warp",
                onSelect = { chosen ->
                    if (chosen == "subscription" && !settings.isSubscription) {
                        onChange(settings.copy(connMode = "subscription"))
                        EngineBridge.note("[ui] 已切换到订阅模式")
                    } else if (chosen == "warp" && settings.isSubscription) {
                        onChange(settings.copy(connMode = "warp"))
                        EngineBridge.note("[ui] 已切换到 WARP 模式")
                    }
                },
            )

            AnimatedVisibility(
                visible = !settings.isSubscription,
                enter = fadeIn(tween(200)),
                exit = fadeOut(tween(150)),
            ) {
                GroupedCard(modifier = Modifier.padding(top = 16.dp)) {
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .padding(horizontal = 16.dp, vertical = 18.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Column(Modifier.weight(1f)) {
                            Text(
                                tr(lang, "WARP 隧道", "WARP Tunnel"),
                                style = MaterialTheme.typography.titleSmall,
                                fontWeight = FontWeight.SemiBold,
                            )
                            Spacer(Modifier.height(2.dp))
                            Text(
                                tr(lang, "已在首页提供协议选择", "Select protocol on Home"),
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                        StatusPill(
                            text = tr(lang, "已启用", "Active"),
                            containerColor = MaterialTheme.colorScheme.primaryContainer,
                            contentColor = MaterialTheme.colorScheme.onPrimaryContainer,
                        )
                    }
                }
            }

            AnimatedVisibility(
                visible = settings.isSubscription,
                enter = expandVertically(tween(240)) + fadeIn(tween(200)),
                exit = shrinkVertically(tween(200)) + fadeOut(tween(150)),
            ) {
                Column(modifier = Modifier.fillMaxWidth()) {
                    Spacer(Modifier.height(16.dp))
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Text(
                            tr(lang, "订阅源", "Subscriptions"),
                            style = MaterialTheme.typography.labelLarge,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            fontWeight = FontWeight.SemiBold,
                            modifier = Modifier
                                .weight(1f)
                                .padding(start = 6.dp),
                        )
                        IconButton(
                            onClick = { refreshAll(true) },
                            enabled = !testing,
                            modifier = Modifier.size(38.dp),
                        ) {
                            if (testing) {
                                CircularProgressIndicator(
                                    modifier = Modifier.size(16.dp),
                                    strokeWidth = 2.dp,
                                    color = MaterialTheme.colorScheme.primary,
                                )
                            } else {
                                Icon(
                                    Icons.Filled.Refresh,
                                    contentDescription = tr(lang, "刷新全部", "Refresh all"),
                                )
                            }
                        }
                        IconButton(
                            onClick = { importSheetOpen = true },
                            modifier = Modifier.size(38.dp),
                        ) {
                            Icon(
                                Icons.Filled.Add,
                                contentDescription = tr(lang, "添加订阅", "Add"),
                            )
                        }
                    }

                    AnimatedVisibility(
                        visible = testing || busyNote.isNotBlank(),
                        enter = expandVertically() + fadeIn(),
                        exit = shrinkVertically() + fadeOut(),
                    ) {
                        Row(
                            modifier = Modifier.padding(start = 6.dp, bottom = 8.dp),
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            CircularProgressIndicator(
                                modifier = Modifier.size(12.dp),
                                strokeWidth = 1.8.dp,
                                color = MaterialTheme.colorScheme.primary,
                            )
                            Spacer(Modifier.width(8.dp))
                            Text(
                                busyNote.ifBlank { tr(lang, "处理中…", "Working…") },
                                style = MaterialTheme.typography.labelSmall,
                                color = MaterialTheme.colorScheme.primary,
                                maxLines = 1,
                                overflow = TextOverflow.Ellipsis,
                            )
                        }
                    }

                    if (sources.isEmpty()) {
                        GroupedCard {
                            Row(
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .clickable { importSheetOpen = true }
                                    .padding(horizontal = 16.dp, vertical = 18.dp),
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                Text(
                                    tr(lang, "暂无订阅，点击右上角 + 添加", "No subscriptions yet. Tap + to add."),
                                    style = MaterialTheme.typography.bodyMedium,
                                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                                )
                            }
                        }
                    } else {
                        SubSources.sorted(sources).forEach { src ->
                            SubSourceCard(
                                src = src,
                                lang = lang,
                                active = src.id in activeIds,
                                onClick = { toggleActive(src.id) },
                                onRefresh = { refreshAll(false) },
                                onTestDelay = { runDelayTest() },
                                onToggleHideDead = {
                                    saveSources(sources.map {
                                        if (it.id == src.id) it.copy(hideDead = !it.hideDead) else it
                                    })
                                },
                                onEdit = { editing = src },
                                onDelete = {
                                    val rest = sources.filterNot { it.id == src.id }
                                    saveSources(rest)
                                    val nextActive = activeIds - src.id
                                    onChange(
                                        settings.copy(
                                            subSources = SubSources.encode(rest),
                                            subActiveIds = nextActive.joinToString(","),
                                            subActive = nextActive.firstOrNull() ?: "",
                                        )
                                    )
                                    // 必须通知引擎（0.2.100）：节点列表读的是引擎里
                                    // 那份「已解析节点」，只改设置它不知道 —— 被删掉
                                    // 的订阅的节点会继续留在列表里，还能被选中，
                                    // 直到下一次 prepareSubNodes 才发现配置没了。
                                    EngineBridge.clearSubNodes(ctx)
                                    reloadNodes()
                                    EngineBridge.note("[ui] 已删除订阅「${src.name}」")
                                },
                            )
                        }
                    }

                    Spacer(Modifier.height(14.dp))
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Text(
                            tr(lang, "节点", "Nodes"),
                            style = MaterialTheme.typography.labelLarge,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            fontWeight = FontWeight.SemiBold,
                            modifier = Modifier
                                .weight(1f)
                                .padding(start = 6.dp),
                        )
                        TextButton(
                            enabled = !testing && sources.isNotEmpty(),
                            onClick = { runDelayTest() },
                        ) {
                            Text(
                                if (testing) tr(lang, "测试中…", "Testing…")
                                else tr(lang, "测延迟", "Test"),
                            )
                        }
                    }
                    NodeList(
                        nodeJson = nodeJson,
                        settings = settings,
                        sources = sources,
                        activeIds = activeIds,
                        testing = testing,
                        collapsed = collapsed,
                        onToggleGroup = { g ->
                            collapsed = if (g in collapsed) collapsed - g else collapsed + g
                        },
                        onChange = onChange,
                    )
                }
            }

            Spacer(Modifier.height(28.dp))
        }
    }

    if (importSheetOpen) {
        MinimalBottomSheet(
            title = tr(lang, "添加订阅", "Add subscription"),
            onDismiss = { importSheetOpen = false },
        ) {
            Column(modifier = Modifier.padding(horizontal = 16.dp)) {
                GroupedCard {
                    ImportActionRow(
                        icon = Icons.Filled.QrCodeScanner,
                        label = tr(lang, "二维码扫描", "Scan QR code"),
                    ) {
                        importSheetOpen = false
                        scanLauncher.launch(
                            ScanOptions()
                                .setDesiredBarcodeFormats(ScanOptions.QR_CODE)
                                .setPrompt(tr(lang, "扫描订阅二维码", "Scan subscription QR"))
                                .setBeepEnabled(false)
                                .setOrientationLocked(false)
                        )
                    }
                    RowDivider()
                    ImportActionRow(
                        icon = Icons.Filled.ContentPaste,
                        label = tr(lang, "从剪贴板导入", "Import from clipboard"),
                    ) {
                        importSheetOpen = false
                        val cm = ctx.getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager
                        val text = cm?.primaryClip?.takeIf { it.itemCount > 0 }
                            ?.getItemAt(0)?.coerceToText(ctx)?.toString().orEmpty()
                        importText(text, tr(lang, "剪贴板订阅", "Clipboard"))
                    }
                    RowDivider()
                    ImportActionRow(
                        icon = Icons.Filled.Description,
                        label = tr(lang, "从文件导入", "Import from file"),
                    ) {
                        importSheetOpen = false
                        fileLauncher.launch(arrayOf("*/*"))
                    }
                    RowDivider()
                    ImportActionRow(
                        icon = Icons.Filled.Edit,
                        label = tr(lang, "手动输入链接", "Enter URL manually"),
                    ) {
                        importSheetOpen = false
                        manualOpen = true
                    }
                }
            }
        }
    }

    if (manualOpen || editing != null) {
        val seed = editing
        SubSourceDialog(
            seed = seed,
            lang = lang,
            onDismiss = { manualOpen = false; editing = null },
            onConfirm = { name, url, ageSecret ->
                val isURL = url.startsWith("http://") || url.startsWith("https://")
                val list = if (seed == null) {
                    sources + if (isURL) {
                        SubSource(
                            name = name.ifBlank { SubSources.nameFromURL(url) },
                            url = url,
                            ageSecret = ageSecret,
                            updatedAt = System.currentTimeMillis(),
                        )
                    } else {
                        SubSource(
                            name = name.ifBlank { tr(lang, "本地订阅", "Local") },
                            content = url,
                            ageSecret = ageSecret,
                            updatedAt = System.currentTimeMillis(),
                        )
                    }
                } else {
                    sources.map {
                        if (it.id != seed.id) {
                            it
                        } else if (isURL) {
                            it.copy(name = name, url = url, content = "", ageSecret = ageSecret)
                        } else {
                            it.copy(name = name, content = url, url = "", ageSecret = ageSecret)
                        }
                    }
                }
                saveSources(list)
                manualOpen = false
                editing = null
                scope.launch {
                    busyNote = tr(lang, "拉取订阅中…", "Fetching…")
                    withContext(Dispatchers.IO) { runCatching { EngineBridge.prepareSubNodesNow(ctx) } }
                    busyNote = ""
                    reloadNodes()
                }
            },
        )
    }
}

@Composable
private fun ImportActionRow(
    icon: ImageVector,
    label: String,
    onClick: () -> Unit,
) {
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(onClick = onClick)
            .padding(horizontal = 16.dp, vertical = 14.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Icon(
            icon,
            contentDescription = null,
            tint = MaterialTheme.colorScheme.primary,
            modifier = Modifier.size(20.dp),
        )
        Spacer(Modifier.width(12.dp))
        Text(label, style = MaterialTheme.typography.bodyLarge)
    }
}

@Composable
private fun SubSourceCard(
    src: SubSource,
    lang: String,
    active: Boolean,
    onClick: () -> Unit,
    onRefresh: () -> Unit,
    onTestDelay: () -> Unit,
    onToggleHideDead: () -> Unit,
    onEdit: () -> Unit,
    onDelete: () -> Unit,
) {
    var menu by remember { mutableStateOf(false) }
    var confirmDelete by remember { mutableStateOf(false) }

    Surface(
        modifier = Modifier
            .fillMaxWidth()
            .padding(vertical = 4.dp)
            .bouncyClickable(pressedScale = 0.985f, onClick = onClick),
        shape = RoundedCornerShape(AppRadius.Card),
        color = if (active) MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.55f)
        else MaterialTheme.colorScheme.surface,
        border = BorderStroke(
            width = if (active) 1.2.dp else 0.8.dp,
            color = if (active) MaterialTheme.colorScheme.primary.copy(alpha = 0.45f)
            else MaterialTheme.colorScheme.outlineVariant,
        ),
    ) {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .padding(start = 16.dp, end = 6.dp, top = 12.dp, bottom = 12.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Column(Modifier.weight(1f)) {
                Text(
                    src.name.ifBlank { tr(lang, "未命名订阅", "Untitled") },
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
                Spacer(Modifier.height(2.dp))
                Text(
                    "${if (src.content.isNotBlank()) tr(lang, "本地", "Local") else tr(lang, "远程", "Remote")} · ${agoText(src.updatedAt, lang)}",
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            if (active) {
                Icon(
                    Icons.Filled.CheckCircle,
                    contentDescription = tr(lang, "已选中", "Selected"),
                    tint = MaterialTheme.colorScheme.primary,
                    modifier = Modifier.size(20.dp),
                )
            }
            Box {
                IconButton(onClick = { menu = true }, modifier = Modifier.size(38.dp)) {
                    Icon(
                        Icons.Filled.MoreVert,
                        contentDescription = tr(lang, "更多", "More"),
                        modifier = Modifier.size(18.dp),
                        tint = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
                DropdownMenu(expanded = menu, onDismissRequest = { menu = false }) {
                    DropdownMenuItem(
                        text = { Text(tr(lang, "刷新节点", "Refresh")) },
                        leadingIcon = { Icon(Icons.Filled.Refresh, null) },
                        onClick = { menu = false; onRefresh() },
                    )
                    DropdownMenuItem(
                        text = { Text(tr(lang, "延迟测试", "Test latency")) },
                        leadingIcon = { Icon(Icons.Filled.NetworkCheck, null) },
                        onClick = { menu = false; onTestDelay() },
                    )
                    DropdownMenuItem(
                        text = {
                            Text(
                                if (src.hideDead) tr(lang, "显示无效节点", "Show timed-out")
                                else tr(lang, "隐藏无效节点", "Hide timed-out"),
                            )
                        },
                        leadingIcon = { Icon(Icons.Filled.VisibilityOff, null) },
                        onClick = { menu = false; onToggleHideDead() },
                    )
                    DropdownMenuItem(
                        text = { Text(tr(lang, "编辑", "Edit")) },
                        leadingIcon = { Icon(Icons.Filled.Edit, null) },
                        onClick = { menu = false; onEdit() },
                    )
                    DropdownMenuItem(
                        text = { Text(tr(lang, "删除", "Delete")) },
                        leadingIcon = { Icon(Icons.Filled.Delete, null) },
                        onClick = { menu = false; confirmDelete = true },
                    )
                }
            }
        }
    }

    if (confirmDelete) {
        AlertDialog(
            onDismissRequest = { confirmDelete = false },
            title = { Text(tr(lang, "删除订阅", "Delete subscription")) },
            text = {
                Text(
                    tr(
                        lang,
                        "删除「${src.name}」并移除其节点？",
                        "Delete \"${src.name}\" and its nodes?",
                    ),
                )
            },
            confirmButton = {
                TextButton(onClick = { confirmDelete = false; onDelete() }) {
                    Text(tr(lang, "删除", "Delete"), color = MaterialTheme.colorScheme.error)
                }
            },
            dismissButton = {
                TextButton(onClick = { confirmDelete = false }) {
                    Text(tr(lang, "取消", "Cancel"))
                }
            },
        )
    }
}

@Composable
private fun SubSourceDialog(
    seed: SubSource?,
    lang: String,
    onDismiss: () -> Unit,
    onConfirm: (name: String, url: String, ageSecret: String) -> Unit,
) {
    var name by remember { mutableStateOf(seed?.name ?: "") }
    var url by remember { mutableStateOf(seed?.url ?: "") }
    var ageSecret by remember { mutableStateOf(seed?.ageSecret ?: "") }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = {
            Text(
                if (seed == null) tr(lang, "添加订阅", "Add subscription")
                else tr(lang, "编辑订阅", "Edit subscription"),
            )
        },
        text = {
            Column(Modifier.heightIn(max = 420.dp).verticalScroll(rememberScrollState())) {
                OutlinedTextField(
                    value = name,
                    onValueChange = { name = it },
                    label = { Text(tr(lang, "名称", "Name")) },
                    singleLine = true,
                    shape = RoundedCornerShape(AppRadius.Control),
                    modifier = Modifier.fillMaxWidth(),
                )
                Spacer(Modifier.height(10.dp))
                OutlinedTextField(
                    value = url,
                    onValueChange = { url = it },
                    label = { Text(tr(lang, "链接或内容", "URL or content")) },
                    minLines = 2,
                    maxLines = 4,
                    shape = RoundedCornerShape(AppRadius.Control),
                    modifier = Modifier.fillMaxWidth(),
                )
                Spacer(Modifier.height(10.dp))
                OutlinedTextField(
                    value = ageSecret,
                    onValueChange = { ageSecret = it },
                    label = { Text(tr(lang, "age 私钥（可选）", "age key (optional)")) },
                    placeholder = { Text("AGE-SECRET-KEY-1…") },
                    singleLine = true,
                    shape = RoundedCornerShape(AppRadius.Control),
                    modifier = Modifier.fillMaxWidth(),
                )
            }
        },
        confirmButton = {
            TextButton(
                enabled = url.isNotBlank(),
                onClick = { onConfirm(name.trim(), url.trim(), ageSecret.trim()) },
            ) { Text(tr(lang, "保存", "Save")) }
        },
        dismissButton = {
            TextButton(onClick = onDismiss) { Text(tr(lang, "取消", "Cancel")) }
        },
    )
}

@Composable
private fun NodeList(
    nodeJson: String,
    settings: AppSettings,
    sources: List<SubSource>,
    activeIds: Set<String>,
    testing: Boolean,
    collapsed: Set<String>,
    onToggleGroup: (String) -> Unit,
    onChange: (AppSettings) -> Unit,
) {
    val lang = settings.lang
    val items = remember(nodeJson, sources, activeIds) {
        val all = runCatching {
            val arr = org.json.JSONArray(nodeJson)
            (0 until arr.length()).mapNotNull { i ->
                val o = arr.optJSONObject(i) ?: return@mapNotNull null
                NodeRow(
                    name = o.optString("name"),
                    type = o.optString("type"),
                    subId = o.optString("subId"),
                    subName = o.optString("subName").ifBlank { "订阅" },
                    delayMs = o.optLong("delayMs", 0),
                )
            }
        }.getOrDefault(emptyList())
        all.filter { n ->
            val src = sources.firstOrNull { it.id == n.subId }
            val selected = activeIds.isEmpty() || n.subId in activeIds
            val hidden = src?.hideDead == true && n.delayMs < 0
            selected && !hidden
        }
    }

    if (items.isEmpty()) {
        GroupedCard {
            Text(
                tr(lang, "暂无可用节点", "No nodes available"),
                style = MaterialTheme.typography.bodyMedium,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.padding(16.dp),
            )
        }
        return
    }

    val groups = items.groupBy { it.subName }
    val ordered = sources.map { it.name }.filter { groups.containsKey(it) } +
        groups.keys.filter { it !in sources.map { s -> s.name } }

    Column(verticalArrangement = Arrangement.spacedBy(10.dp)) {
        ordered.forEach { group ->
            val nodes = groups[group] ?: return@forEach
            val isExpanded = group !in collapsed
            val arrowRotation by animateFloatAsState(
                targetValue = if (isExpanded) 180f else 0f,
                animationSpec = tween(220),
                label = "nodeGroupArrow",
            )
            GroupedCard {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable { onToggleGroup(group) }
                        .padding(horizontal = 16.dp, vertical = 13.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        group.ifBlank { tr(lang, "订阅", "Subscription") },
                        style = MaterialTheme.typography.titleSmall,
                        fontWeight = FontWeight.SemiBold,
                        color = MaterialTheme.colorScheme.primary,
                        modifier = Modifier.weight(1f),
                    )
                    Text(
                        "${nodes.size}",
                        style = MaterialTheme.typography.labelMedium,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                    Spacer(Modifier.width(4.dp))
                    Icon(
                        Icons.Filled.ExpandMore,
                        contentDescription = null,
                        modifier = Modifier
                            .size(18.dp)
                            .graphicsLayer { rotationZ = arrowRotation },
                        tint = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }

                AnimatedVisibility(
                    visible = isExpanded,
                    enter = expandVertically(tween(240)) + fadeIn(tween(180)),
                    exit = shrinkVertically(tween(200)) + fadeOut(tween(140)),
                ) {
                    Column(Modifier.fillMaxWidth()) {
                        nodes.forEach { node ->
                            RowDivider()
                            val selected = !settings.subNodeAuto && settings.subSelectedNode == node.name
                            Row(
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .clickable {
                                        if (selected) {
                                            onChange(settings.copy(subNodeAuto = true))
                                        } else {
                                            onChange(settings.copy(subNodeAuto = false, subSelectedNode = node.name))
                                        }
                                    }
                                    .padding(horizontal = 16.dp, vertical = 11.dp),
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                Column(Modifier.weight(1f)) {
                                    Text(
                                        node.name,
                                        style = MaterialTheme.typography.bodyMedium,
                                        fontWeight = if (selected) FontWeight.SemiBold else FontWeight.Normal,
                                        color = if (selected) MaterialTheme.colorScheme.primary
                                        else MaterialTheme.colorScheme.onSurface,
                                        maxLines = 1,
                                        overflow = TextOverflow.Ellipsis,
                                    )
                                    if (node.type.isNotBlank()) {
                                        Text(
                                            node.type,
                                            style = MaterialTheme.typography.labelSmall,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                        )
                                    }
                                }
                                Spacer(Modifier.width(10.dp))
                                Text(
                                    when {
                                        node.delayMs > 0 -> "${node.delayMs} ms"
                                        node.delayMs == 0L && testing -> tr(lang, "测试中…", "Testing…")
                                        node.delayMs == 0L -> tr(lang, "未测", "Untested")
                                        else -> tr(lang, "超时", "Timeout")
                                    },
                                    style = MaterialTheme.typography.labelMedium,
                                    color = when {
                                        node.delayMs > 0 -> MaterialTheme.colorScheme.primary
                                        node.delayMs == 0L -> MaterialTheme.colorScheme.onSurfaceVariant
                                        else -> MaterialTheme.colorScheme.error
                                    },
                                )
                                if (selected) {
                                    Spacer(Modifier.width(8.dp))
                                    Icon(
                                        Icons.Filled.Check,
                                        contentDescription = null,
                                        modifier = Modifier.size(16.dp),
                                        tint = MaterialTheme.colorScheme.primary,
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

private fun agoText(ms: Long, lang: String): String {
    if (ms <= 0) return tr(lang, "未更新", "Never")
    val diff = System.currentTimeMillis() - ms
    return when {
        diff < TimeUnit.MINUTES.toMillis(1) -> tr(lang, "刚刚", "Just now")
        diff < TimeUnit.HOURS.toMillis(1) -> {
            val m = TimeUnit.MILLISECONDS.toMinutes(diff)
            tr(lang, "$m 分钟前", "${m}m ago")
        }
        diff < TimeUnit.DAYS.toMillis(1) -> {
            val h = TimeUnit.MILLISECONDS.toHours(diff)
            tr(lang, "$h 小时前", "${h}h ago")
        }
        else -> {
            val d = TimeUnit.MILLISECONDS.toDays(diff)
            tr(lang, "$d 天前", "${d}d ago")
        }
    }
}

private data class NodeRow(
    val name: String,
    val type: String,
    val subId: String,
    val subName: String,
    val delayMs: Long,
)
