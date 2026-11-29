package com.xiaohe.vpn.ui

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import androidx.compose.animation.AnimatedContent
import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.animateColorAsState
import androidx.compose.animation.core.FastOutSlowInEasing
import androidx.compose.animation.core.LinearEasing
import androidx.compose.animation.core.RepeatMode
import androidx.compose.animation.core.animateDpAsState
import androidx.compose.animation.core.animateFloat
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.animation.core.infiniteRepeatable
import androidx.compose.animation.core.rememberInfiniteTransition
import androidx.compose.animation.core.tween
import androidx.compose.animation.fadeIn
import androidx.compose.animation.fadeOut
import androidx.compose.animation.slideInVertically
import androidx.compose.animation.slideOutVertically
import androidx.compose.animation.togetherWith
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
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
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.ArrowDownward
import androidx.compose.material.icons.filled.ArrowUpward
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.ChevronRight
import androidx.compose.material.icons.filled.ContentCopy
import androidx.compose.material.icons.filled.DarkMode
import androidx.compose.material.icons.filled.LightMode
import androidx.compose.material.icons.filled.Menu
import androidx.compose.material.icons.filled.PowerSettingsNew
import androidx.compose.material.icons.filled.Share
import androidx.compose.material.icons.outlined.Terminal
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.VerticalDivider
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.core.content.FileProvider
import com.xiaohe.vpn.AppLang
import com.xiaohe.vpn.AppSettings
import com.xiaohe.vpn.EngineBridge
import com.xiaohe.vpn.PROTOCOLS
import com.xiaohe.vpn.VpnState
import com.xiaohe.vpn.countryDisplayName
import com.xiaohe.vpn.flagEmoji
import com.xiaohe.vpn.protoLabel
import com.xiaohe.vpn.tr
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.withContext
import org.json.JSONArray
import java.io.File
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

private const val HOME_LOG_TAIL = 60

/**
 * 极简首页：顶栏 + 连接仪表盘 + 核心指标卡 + 协议/节点快捷卡 + 日志抽屉入口。
 */
@Composable
fun HomeScreen(
    state: VpnState,
    settings: AppSettings,
    onToggle: () -> Unit,
    onProtoChange: (String) -> Unit,
    onNodeChange: (node: String, auto: Boolean) -> Unit = { _, _ -> },
    onOpenMenu: () -> Unit,
    onToggleTheme: () -> Unit,
) {
    val ctx = LocalContext.current
    val lang = settings.lang

    LaunchedEffect(state.isConnected) {
        if (!state.isConnected) {
            withContext(Dispatchers.IO) { EngineBridge.refreshLocalIp(ctx) }
        }
    }

    LaunchedEffect(state.isConnected, state.isBusy) {
        if (state.isConnected || state.isBusy) {
            while (true) {
                EngineBridge.refresh()
                delay(1_000)
            }
        } else {
            EngineBridge.refresh()
        }
    }

    var frozenLogs by remember { mutableStateOf<List<String>?>(null) }
    LaunchedEffect(settings.logAutoScroll, state.isConnected) {
        frozenLogs = if (settings.logAutoScroll) null else EngineBridge.state.value.logs
    }
    val shownLogs = frozenLogs ?: state.logs

    var showSelectorSheet by remember { mutableStateOf(false) }
    var showLogsSheet by remember { mutableStateOf(false) }

    Column(
        modifier = Modifier
            .fillMaxSize()
            .background(MaterialTheme.colorScheme.background)
            .statusBarsPadding()
            .navigationBarsPadding()
            .verticalScroll(rememberScrollState())
            .padding(horizontal = 16.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        HomeTopBar(
            state = state,
            settings = settings,
            onOpenMenu = onOpenMenu,
            onToggleTheme = onToggleTheme,
        )

        Spacer(Modifier.height(14.dp))
        ConnectDial(state = state, lang = lang, onToggle = onToggle)
        Spacer(Modifier.height(18.dp))

        StatusCard(
            state = state,
            lang = lang,
            onRetryExitInfo = { EngineBridge.refreshSubExitInfo(ctx) },
        )
        Spacer(Modifier.height(12.dp))

        ConnectionCard(
            state = state,
            settings = settings,
            onOpenPicker = { showSelectorSheet = true },
        )
        Spacer(Modifier.height(12.dp))

        LogSummaryBar(
            logs = shownLogs,
            lang = lang,
            onClick = { showLogsSheet = true },
        )
        Spacer(Modifier.height(24.dp))
    }

    if (showSelectorSheet) {
        if (settings.isSubscription) {
            NodePickerSheet(
                settings = settings,
                switching = state.isConnected || state.isBusy,
                onSelect = { node, auto ->
                    showSelectorSheet = false
                    onNodeChange(node, auto)
                },
                onDismiss = { showSelectorSheet = false },
            )
        } else {
            ProtoPickerSheet(
                current = settings.proto,
                switching = state.isConnected || state.isBusy,
                lang = lang,
                onSelect = { proto ->
                    showSelectorSheet = false
                    onProtoChange(proto)
                },
                onDismiss = { showSelectorSheet = false },
            )
        }
    }

    if (showLogsSheet) {
        LogBottomSheet(
            logs = shownLogs,
            lang = lang,
            onDismiss = { showLogsSheet = false },
        )
    }
}

@Composable
private fun HomeTopBar(
    state: VpnState,
    settings: AppSettings,
    onOpenMenu: () -> Unit,
    onToggleTheme: () -> Unit,
) {
    val lang = settings.lang
    val dark = settings.theme == "dark"

    Row(
        modifier = Modifier
            .fillMaxWidth()
            .padding(top = 6.dp, bottom = 2.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        IconButton(onClick = onOpenMenu, modifier = Modifier.size(42.dp)) {
            Icon(
                Icons.Filled.Menu,
                contentDescription = tr(lang, "菜单", "Menu"),
                tint = MaterialTheme.colorScheme.onSurface,
            )
        }
        Spacer(Modifier.width(4.dp))
        Text(
            "Xehn",
            style = MaterialTheme.typography.titleLarge,
            fontWeight = FontWeight.Bold,
            letterSpacing = 0.4.sp,
            maxLines = 1,
        )
        Spacer(Modifier.width(10.dp))
        AnimatedVisibility(
            visible = state.isConnected || state.isBusy,
            enter = fadeIn(tween(200)),
            exit = fadeOut(tween(150)),
        ) {
            StatusPill(
                text = if (state.isConnected) {
                    if (settings.isProxyMode) "SOCKS5" else "VPN"
                } else {
                    tr(lang, "连接中", "Connecting")
                },
                containerColor = if (state.isConnected) MaterialTheme.colorScheme.tertiaryContainer
                else MaterialTheme.colorScheme.secondaryContainer,
                contentColor = if (state.isConnected) MaterialTheme.colorScheme.onTertiaryContainer
                else MaterialTheme.colorScheme.onSecondaryContainer,
                dotColor = if (state.isConnected) MaterialTheme.colorScheme.tertiary
                else MaterialTheme.colorScheme.secondary,
            )
        }
        Spacer(Modifier.weight(1f))
        val themeInteraction = remember { MutableInteractionSource() }
        val themeScale = rememberSpringPressScale(themeInteraction, pressedScale = 0.9f)
        IconButton(
            onClick = onToggleTheme,
            interactionSource = themeInteraction,
            modifier = Modifier
                .size(42.dp)
                .graphicsLayer { scaleX = themeScale; scaleY = themeScale },
        ) {
            Icon(
                if (dark) Icons.Filled.LightMode else Icons.Filled.DarkMode,
                contentDescription = tr(lang, "切换主题", "Toggle theme"),
                tint = MaterialTheme.colorScheme.primary,
            )
        }
    }
}

@Composable
private fun ConnectDial(state: VpnState, lang: String, onToggle: () -> Unit) {
    val connected = state.isConnected
    val busy = state.isBusy
    val isError = state.state == "error"

    val accent by animateColorAsState(
        targetValue = when {
            connected -> MaterialTheme.colorScheme.primary
            busy -> MaterialTheme.colorScheme.secondary
            isError -> MaterialTheme.colorScheme.error
            else -> MaterialTheme.colorScheme.primary
        },
        animationSpec = tween(320),
        label = "dialAccent",
    )
    val surfaceBg by animateColorAsState(
        targetValue = if (connected) accent else MaterialTheme.colorScheme.surface,
        animationSpec = tween(320),
        label = "dialBg",
    )
    val iconTint by animateColorAsState(
        targetValue = if (connected) Color.White else if (isError) MaterialTheme.colorScheme.error else accent,
        animationSpec = tween(260),
        label = "dialIconTint",
    )
    val shadowDp by animateDpAsState(
        targetValue = when {
            connected -> 10.dp
            busy -> 5.dp
            else -> 3.dp
        },
        animationSpec = tween(320),
        label = "dialElevation",
    )
    val connectedRingSweep by animateFloatAsState(
        targetValue = if (connected) 360f else 0f,
        animationSpec = tween(durationMillis = 480, easing = FastOutSlowInEasing),
        label = "dialRingSweep",
    )
    val iconScale by animateFloatAsState(
        targetValue = if (connected) 1.08f else 1f,
        animationSpec = tween(durationMillis = 280, easing = FastOutSlowInEasing),
        label = "dialIconScale",
    )

    val interactionSource = remember { MutableInteractionSource() }
    val pressScale = rememberSpringPressScale(interactionSource, pressedScale = 0.92f)

    val infinite = rememberInfiniteTransition(label = "dialMotion")
    val spinAngle by infinite.animateFloat(
        initialValue = 0f,
        targetValue = 360f,
        animationSpec = infiniteRepeatable(
            animation = tween(durationMillis = 1050, easing = LinearEasing),
            repeatMode = RepeatMode.Restart,
        ),
        label = "dialSpin",
    )
    val orbitalSweep by infinite.animateFloat(
        initialValue = 48f,
        targetValue = 132f,
        animationSpec = infiniteRepeatable(
            animation = tween(durationMillis = 900, easing = FastOutSlowInEasing),
            repeatMode = RepeatMode.Reverse,
        ),
        label = "dialOrbitalSweep",
    )
    val breath by infinite.animateFloat(
        initialValue = 0f,
        targetValue = 1f,
        animationSpec = infiniteRepeatable(
            animation = tween(durationMillis = 1800, easing = FastOutSlowInEasing),
            repeatMode = RepeatMode.Reverse,
        ),
        label = "dialBreath",
    )

    val glowAlpha by animateFloatAsState(
        targetValue = when {
            connected -> 0.20f + 0.08f * breath
            busy -> 0.14f + 0.08f * breath
            isError -> 0.12f
            else -> 0f
        },
        animationSpec = tween(320),
        label = "dialGlowAlpha",
    )
    val outlineTrackColor = MaterialTheme.colorScheme.outlineVariant

    Column(horizontalAlignment = Alignment.CenterHorizontally) {
        Box(
            modifier = Modifier.size(164.dp),
            contentAlignment = Alignment.Center,
        ) {
            // Smooth radial ambient aura (zero hard bullseye step circles)
            Canvas(modifier = Modifier.fillMaxSize()) {
                if (glowAlpha > 0.01f) {
                    val auraScale = if (connected || busy) 0.94f + 0.06f * breath else 0.92f
                    val r = (size.minDimension / 2f) * auraScale
                    drawCircle(
                        brush = Brush.radialGradient(
                            0.0f to accent.copy(alpha = glowAlpha),
                            0.55f to accent.copy(alpha = glowAlpha * 0.35f),
                            1.0f to Color.Transparent,
                            radius = r,
                        ),
                        radius = r,
                    )
                }
            }

            // Outer precision progress / status ring
            Canvas(modifier = Modifier.size(124.dp)) {
                val strokePx = 2.4.dp.toPx()
                drawArc(
                    color = if (busy || connected) accent.copy(alpha = 0.16f)
                    else outlineTrackColor.copy(alpha = 0.55f),
                    startAngle = 0f,
                    sweepAngle = 360f,
                    useCenter = false,
                    style = Stroke(width = 1.6.dp.toPx()),
                )
                if (busy) {
                    drawArc(
                        color = accent,
                        startAngle = spinAngle - 90f,
                        sweepAngle = orbitalSweep,
                        useCenter = false,
                        style = Stroke(width = strokePx, cap = StrokeCap.Round),
                    )
                } else if (connectedRingSweep > 1f) {
                    drawArc(
                        color = accent,
                        startAngle = -90f,
                        sweepAngle = connectedRingSweep,
                        useCenter = false,
                        style = Stroke(width = strokePx, cap = StrokeCap.Round),
                    )
                } else if (isError) {
                    drawArc(
                        color = accent.copy(alpha = 0.7f),
                        startAngle = 0f,
                        sweepAngle = 360f,
                        useCenter = false,
                        style = Stroke(width = 1.8.dp.toPx()),
                    )
                }
            }

            val corePulse = if (busy) 0.985f + 0.02f * breath else 1f
            Surface(
                onClick = onToggle,
                interactionSource = interactionSource,
                shape = CircleShape,
                color = surfaceBg,
                border = BorderStroke(
                    width = 1.dp,
                    color = when {
                        connected -> Color.White.copy(alpha = 0.24f)
                        isError -> accent.copy(alpha = 0.65f)
                        else -> outlineTrackColor.copy(alpha = 0.9f)
                    },
                ),
                shadowElevation = shadowDp,
                modifier = Modifier
                    .size(102.dp)
                    .graphicsLayer {
                        scaleX = pressScale * corePulse
                        scaleY = pressScale * corePulse
                    },
            ) {
                Box(
                    modifier = if (connected) {
                        Modifier
                            .fillMaxSize()
                            .background(
                                Brush.verticalGradient(
                                    listOf(accent, accent.copy(alpha = 0.85f))
                                )
                            )
                    } else {
                        Modifier.fillMaxSize()
                    },
                    contentAlignment = Alignment.Center,
                ) {
                    Icon(
                        Icons.Filled.PowerSettingsNew,
                        contentDescription = tr(lang, "连接开关", "Toggle connection"),
                        tint = iconTint,
                        modifier = Modifier
                            .size(36.dp)
                            .graphicsLayer {
                                scaleX = iconScale
                                scaleY = iconScale
                            },
                    )
                }
            }
        }

        Spacer(Modifier.height(6.dp))
        val statusText = statusTitle(state, lang)
        AnimatedContent(
            targetState = Triple(statusText, state.state, connected),
            transitionSpec = {
                (fadeIn(tween(200)) + slideInVertically(tween(200)) { it / 4 }) togetherWith
                    (fadeOut(tween(150)) + slideOutVertically(tween(150)) { -it / 4 })
            },
            label = "dialStatusTransition",
        ) { (labelText, st, isConn) ->
            val stError = st == "error"
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(6.dp),
            ) {
                Box(
                    Modifier
                        .size(7.dp)
                        .clip(CircleShape)
                        .background(
                            when {
                                isConn -> accent
                                st == "connecting" || st == "stopping" -> accent
                                stError -> MaterialTheme.colorScheme.error
                                else -> MaterialTheme.colorScheme.outline
                            }
                        ),
                )
                Text(
                    labelText,
                    style = MaterialTheme.typography.titleMedium,
                    fontWeight = FontWeight.SemiBold,
                    color = when {
                        isConn -> MaterialTheme.colorScheme.primary
                        stError -> MaterialTheme.colorScheme.error
                        else -> MaterialTheme.colorScheme.onSurface
                    },
                )
            }
        }
        if (isError && state.message.isNotBlank()) {
            Spacer(Modifier.height(6.dp))
            Text(
                state.message,
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.error,
                maxLines = 2,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier
                    .clip(RoundedCornerShape(AppRadius.Pill))
                    .background(MaterialTheme.colorScheme.errorContainer.copy(alpha = 0.55f))
                    .padding(horizontal = 12.dp, vertical = 4.dp),
            )
        }
    }
}

@Composable
private fun StatusCard(
    state: VpnState,
    lang: String,
    onRetryExitInfo: () -> Unit,
) {
    GroupedCard {
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 16.dp, vertical = 16.dp),
            horizontalAlignment = Alignment.CenterHorizontally,
        ) {
            IpPill(state = state, lang = lang, onRetry = onRetryExitInfo)

            Spacer(Modifier.height(16.dp))
            Row(
                modifier = Modifier.fillMaxWidth(),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                MetricCell(
                    modifier = Modifier.weight(1f),
                    label = tr(lang, "时长", "Uptime"),
                    value = formatUptime(state.uptimeMs),
                    mono = true,
                )
                VerticalDivider(
                    modifier = Modifier.height(32.dp),
                    thickness = 0.6.dp,
                    color = MaterialTheme.colorScheme.outlineVariant,
                )
                SpeedCell(
                    modifier = Modifier.weight(1f),
                    down = true,
                    bps = if (state.isConnected) state.downBps else 0L,
                    total = state.downTotal,
                )
                VerticalDivider(
                    modifier = Modifier.height(32.dp),
                    thickness = 0.6.dp,
                    color = MaterialTheme.colorScheme.outlineVariant,
                )
                SpeedCell(
                    modifier = Modifier.weight(1f),
                    down = false,
                    bps = if (state.isConnected) state.upBps else 0L,
                    total = state.upTotal,
                )
            }

            if (state.isConnected) {
                Spacer(Modifier.height(14.dp))
                Row(
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    StatusPill(
                        text = if (state.vpnUp) {
                            tr(lang, "系统 VPN", "System VPN")
                        } else {
                            tr(lang, "VPN 未启用", "VPN inactive")
                        },
                        containerColor = if (state.vpnUp) MaterialTheme.colorScheme.tertiaryContainer
                        else MaterialTheme.colorScheme.errorContainer,
                        contentColor = if (state.vpnUp) MaterialTheme.colorScheme.onTertiaryContainer
                        else MaterialTheme.colorScheme.onErrorContainer,
                        dotColor = if (state.vpnUp) MaterialTheme.colorScheme.tertiary
                        else MaterialTheme.colorScheme.error,
                    )
                    if (state.egress.isNotEmpty()) {
                        StatusPill(
                            text = when (state.egress) {
                                "openvpn" -> "OpenVPN"
                                "sub" -> tr(lang, "订阅出口", "Subscription")
                                else -> "Psiphon"
                            },
                            containerColor = MaterialTheme.colorScheme.secondaryContainer,
                            contentColor = MaterialTheme.colorScheme.onSecondaryContainer,
                        )
                    }
                }
            }
        }
    }
}

@Composable
private fun MetricCell(
    modifier: Modifier,
    label: String,
    value: String,
    mono: Boolean = false,
) {
    Column(
        modifier = modifier.padding(horizontal = 4.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        Text(
            value,
            style = MaterialTheme.typography.titleSmall.copy(
                fontFamily = if (mono) FontFamily.Monospace else FontFamily.Default,
            ),
            fontWeight = FontWeight.SemiBold,
            maxLines = 1,
        )
        Spacer(Modifier.height(2.dp))
        Text(
            label,
            style = MaterialTheme.typography.labelSmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
            maxLines = 1,
        )
    }
}

@Composable
private fun SpeedCell(
    modifier: Modifier,
    down: Boolean,
    bps: Long,
    total: Long,
) {
    Column(
        modifier = modifier.padding(horizontal = 4.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Icon(
                if (down) Icons.Filled.ArrowDownward else Icons.Filled.ArrowUpward,
                contentDescription = null,
                tint = if (down) MaterialTheme.colorScheme.secondary else MaterialTheme.colorScheme.primary,
                modifier = Modifier.size(13.dp),
            )
            Spacer(Modifier.width(3.dp))
            Text(
                formatBps(bps),
                style = MaterialTheme.typography.titleSmall,
                fontWeight = FontWeight.SemiBold,
                maxLines = 1,
            )
        }
        Spacer(Modifier.height(2.dp))
        Text(
            formatBytes(total),
            style = MaterialTheme.typography.labelSmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
            maxLines = 1,
        )
    }
}

@Composable
private fun IpPill(state: VpnState, lang: String, onRetry: () -> Unit) {
    val unresolved = state.isConnected && state.exitInfoState in setOf("pending", "failed")
    val cc = if (unresolved) "" else state.displayCountry.uppercase()
    val ip = state.displayIp
    val failed = state.isConnected && state.exitInfoState == "failed"
    val label = when {
        state.isConnected && state.exitInfoState == "pending" -> tr(lang, "获取中…", "Loading…")
        failed -> tr(lang, "获取失败 · 重试", "Failed · Retry")
        ip.isBlank() -> tr(lang, "获取中…", "Loading…")
        else -> ip
    }
    val locale = if (AppLang.isEnglish(lang)) Locale.ENGLISH else Locale.SIMPLIFIED_CHINESE

    Surface(
        shape = RoundedCornerShape(AppRadius.Pill),
        color = MaterialTheme.colorScheme.surfaceVariant,
        modifier = if (failed) Modifier.clip(RoundedCornerShape(AppRadius.Pill)).bouncyClickable(onClick = onRetry) else Modifier,
    ) {
        Row(
            modifier = Modifier.padding(horizontal = 14.dp, vertical = 7.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Text(
                if (state.isConnected) tr(lang, "出口", "Exit") else tr(lang, "本机", "Local"),
                style = MaterialTheme.typography.labelMedium,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            Spacer(Modifier.width(8.dp))
            Text(if (cc.isBlank()) "🏳" else flagEmoji(cc), fontSize = 16.sp)
            Spacer(Modifier.width(6.dp))
            Text(
                label,
                style = MaterialTheme.typography.titleSmall.copy(fontFamily = FontFamily.Monospace),
                fontWeight = FontWeight.SemiBold,
                maxLines = 1,
            )
            if (cc.isNotBlank()) {
                Spacer(Modifier.width(8.dp))
                Text(
                    "${countryDisplayName(cc, locale)} $cc",
                    style = MaterialTheme.typography.labelMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1,
                )
            }
        }
    }
}

@Composable
private fun ConnectionCard(
    state: VpnState,
    settings: AppSettings,
    onOpenPicker: () -> Unit,
) {
    val lang = settings.lang
    GroupedCard {
        if (settings.isSubscription) {
            val currentNode = if (settings.subNodeAuto) {
                tr(lang, "自动（最快）", "Auto (Fastest)")
            } else {
                settings.subSelectedNode.ifBlank { tr(lang, "自动（最快）", "Auto (Fastest)") }
            }
            NavSettingRow(
                title = tr(lang, "节点", "Node"),
                value = currentNode,
                valueColor = MaterialTheme.colorScheme.primary,
                onClick = onOpenPicker,
            )
        } else {
            NavSettingRow(
                title = tr(lang, "连接协议", "Protocol"),
                value = protoLabel(settings.proto),
                valueColor = MaterialTheme.colorScheme.primary,
                onClick = onOpenPicker,
            )
        }
        RowDivider()
        LatencyRow(state = state, lang = lang)
    }
}

@Composable
private fun LatencyRow(state: VpnState, lang: String) {
    val bars = pingBars(state.latencyMs)
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 16.dp, vertical = 14.dp),
    ) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Text(
                tr(lang, "延迟", "Latency"),
                style = MaterialTheme.typography.bodyLarge,
                modifier = Modifier.weight(1f),
            )
            Text(
                if (state.isConnected) formatLatency(state.latencyMs) else "—",
                style = MaterialTheme.typography.titleSmall,
                fontWeight = FontWeight.SemiBold,
            )
            Spacer(Modifier.width(8.dp))
            Text(
                pingLabel(bars, state.isConnected, lang),
                style = MaterialTheme.typography.labelMedium,
                color = if (state.isConnected && bars >= 3) MaterialTheme.colorScheme.tertiary
                else MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        Spacer(Modifier.height(10.dp))
        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.spacedBy(5.dp),
        ) {
            repeat(4) { i ->
                val active = state.isConnected && i < bars
                val barColor by animateColorAsState(
                    targetValue = if (active) MaterialTheme.colorScheme.primary
                    else MaterialTheme.colorScheme.outlineVariant,
                    animationSpec = tween(220),
                    label = "latencyBar$i",
                )
                Box(
                    Modifier
                        .weight(1f)
                        .height(5.dp)
                        .background(barColor, RoundedCornerShape(3.dp)),
                )
            }
        }
    }
}

@Composable
private fun LogSummaryBar(
    logs: List<String>,
    lang: String,
    onClick: () -> Unit,
) {
    val latest = logs.lastOrNull()?.trim().orEmpty()
    GroupedCard {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .clickable(onClick = onClick)
                .padding(horizontal = 16.dp, vertical = 13.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Icon(
                Icons.Outlined.Terminal,
                contentDescription = null,
                tint = MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.size(18.dp),
            )
            Spacer(Modifier.width(10.dp))
            Column(Modifier.weight(1f)) {
                Text(
                    tr(lang, "运行日志", "Logs"),
                    style = MaterialTheme.typography.bodyLarge,
                )
                if (latest.isNotEmpty()) {
                    Text(
                        latest,
                        style = MaterialTheme.typography.labelSmall.copy(fontFamily = FontFamily.Monospace),
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
            }
            Spacer(Modifier.width(8.dp))
            Surface(
                shape = RoundedCornerShape(AppRadius.Pill),
                color = MaterialTheme.colorScheme.surfaceVariant,
            ) {
                Text(
                    "${logs.size}",
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    modifier = Modifier.padding(horizontal = 8.dp, vertical = 3.dp),
                )
            }
            Spacer(Modifier.width(4.dp))
            Icon(
                Icons.Filled.ChevronRight,
                contentDescription = null,
                tint = MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.size(18.dp),
            )
        }
    }
}

@Composable
private fun ProtoPickerSheet(
    current: String,
    switching: Boolean,
    lang: String,
    onSelect: (String) -> Unit,
    onDismiss: () -> Unit,
) {
    MinimalBottomSheet(
        title = tr(lang, "选择连接协议", "Select protocol"),
        onDismiss = onDismiss,
        actions = {
            if (switching) {
                StatusPill(
                    text = tr(lang, "切换将重连", "Reconnects"),
                    containerColor = MaterialTheme.colorScheme.surfaceVariant,
                    contentColor = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        },
    ) {
        Column(modifier = Modifier.padding(horizontal = 16.dp)) {
            GroupedCard {
                PROTOCOLS.forEachIndexed { idx, p ->
                    val selected = p.id == current
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .clickable(enabled = p.ready) { onSelect(p.id) }
                            .padding(horizontal = 16.dp, vertical = 14.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            p.label,
                            style = MaterialTheme.typography.bodyLarge,
                            fontWeight = if (selected) FontWeight.SemiBold else FontWeight.Normal,
                            color = when {
                                !p.ready -> MaterialTheme.colorScheme.onSurfaceVariant.copy(alpha = 0.5f)
                                selected -> MaterialTheme.colorScheme.primary
                                else -> MaterialTheme.colorScheme.onSurface
                            },
                            modifier = Modifier.weight(1f),
                        )
                        if (selected) {
                            Icon(
                                Icons.Filled.Check,
                                contentDescription = null,
                                tint = MaterialTheme.colorScheme.primary,
                                modifier = Modifier.size(18.dp),
                            )
                        }
                    }
                    if (idx < PROTOCOLS.lastIndex) RowDivider()
                }
            }
        }
    }
}

@Composable
private fun NodePickerSheet(
    settings: AppSettings,
    switching: Boolean,
    onSelect: (String, Boolean) -> Unit,
    onDismiss: () -> Unit,
) {
    val ctx = LocalContext.current
    val lang = settings.lang
    var raw by remember { mutableStateOf("[]") }
    LaunchedEffect(settings.subSources, settings.isSubscription) {
        if (settings.isSubscription) {
            raw = withContext(Dispatchers.IO) { EngineBridge.subNodeList(ctx) }
        }
    }
    val items = remember(raw) {
        runCatching {
            val arr = JSONArray(raw)
            (0 until arr.length()).mapNotNull { i ->
                val o = arr.optJSONObject(i) ?: return@mapNotNull null
                Triple(
                    o.optString("name"),
                    o.optString("group").ifBlank { o.optString("subName").ifBlank { "订阅" } },
                    o.optLong("delayMs", 0),
                )
            }
        }.getOrDefault(emptyList())
    }

    MinimalBottomSheet(
        title = tr(lang, "选择节点", "Select node"),
        onDismiss = onDismiss,
        actions = {
            if (switching) {
                StatusPill(
                    text = tr(lang, "切换将重连", "Reconnects"),
                    containerColor = MaterialTheme.colorScheme.surfaceVariant,
                    contentColor = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        },
    ) {
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .heightIn(max = 420.dp)
                .verticalScroll(rememberScrollState())
                .padding(horizontal = 16.dp),
        ) {
            GroupedCard {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable { onSelect("", true) }
                        .padding(horizontal = 16.dp, vertical = 14.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        tr(lang, "自动（测速最快）", "Auto (Fastest)"),
                        style = MaterialTheme.typography.bodyLarge,
                        fontWeight = if (settings.subNodeAuto) FontWeight.SemiBold else FontWeight.Normal,
                        color = if (settings.subNodeAuto) MaterialTheme.colorScheme.primary
                        else MaterialTheme.colorScheme.onSurface,
                        modifier = Modifier.weight(1f),
                    )
                    if (settings.subNodeAuto) {
                        Icon(
                            Icons.Filled.Check,
                            contentDescription = null,
                            tint = MaterialTheme.colorScheme.primary,
                            modifier = Modifier.size(18.dp),
                        )
                    }
                }
                if (items.isEmpty()) {
                    RowDivider()
                    Text(
                        tr(lang, "暂无订阅节点，请前往「模式」页添加订阅", "No nodes yet. Add a subscription in Mode."),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        modifier = Modifier.padding(16.dp),
                    )
                } else {
                    items.forEach { (name, group, delay) ->
                        RowDivider()
                        val selected = !settings.subNodeAuto && settings.subSelectedNode == name
                        Row(
                            modifier = Modifier
                                .fillMaxWidth()
                                .clickable { onSelect(name, false) }
                                .padding(horizontal = 16.dp, vertical = 12.dp),
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Column(Modifier.weight(1f)) {
                                Text(
                                    name,
                                    style = MaterialTheme.typography.bodyMedium,
                                    fontWeight = if (selected) FontWeight.SemiBold else FontWeight.Normal,
                                    color = if (selected) MaterialTheme.colorScheme.primary
                                    else MaterialTheme.colorScheme.onSurface,
                                    maxLines = 1,
                                    overflow = TextOverflow.Ellipsis,
                                )
                                Text(
                                    group,
                                    style = MaterialTheme.typography.labelSmall,
                                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    maxLines = 1,
                                )
                            }
                            Spacer(Modifier.width(8.dp))
                            Text(
                                when {
                                    delay > 0 -> "$delay ms"
                                    delay == 0L -> tr(lang, "未测", "Untested")
                                    else -> tr(lang, "超时", "Timeout")
                                },
                                style = MaterialTheme.typography.labelMedium,
                                color = when {
                                    delay > 0 -> MaterialTheme.colorScheme.primary
                                    delay < 0 -> MaterialTheme.colorScheme.error
                                    else -> MaterialTheme.colorScheme.onSurfaceVariant
                                },
                            )
                            if (selected) {
                                Spacer(Modifier.width(8.dp))
                                Icon(
                                    Icons.Filled.Check,
                                    contentDescription = null,
                                    tint = MaterialTheme.colorScheme.primary,
                                    modifier = Modifier.size(17.dp),
                                )
                            }
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun LogBottomSheet(
    logs: List<String>,
    lang: String,
    onDismiss: () -> Unit,
) {
    val ctx = LocalContext.current
    val shareLogs = {
        val text = EngineBridge.logsText()
        if (text.isBlank()) {
            EngineBridge.note("[ui] 没有可分享的日志")
        } else {
            try {
                val dir = File(ctx.cacheDir, "logs").apply { mkdirs() }
                val f = File(dir, "xhwarp-log-${logStamp()}.txt").apply { writeText(text) }
                val uri = FileProvider.getUriForFile(ctx, "${ctx.packageName}.fileprovider", f)
                val send = Intent(Intent.ACTION_SEND).apply {
                    type = "text/plain"
                    putExtra(Intent.EXTRA_STREAM, uri)
                    putExtra(Intent.EXTRA_SUBJECT, "xhwarp 日志")
                    addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
                }
                ctx.startActivity(Intent.createChooser(send, tr(lang, "分享运行日志", "Share logs")))
                EngineBridge.note("[ui] 已准备分享日志（${text.lineSequence().count()} 行）")
            } catch (t: Throwable) {
                EngineBridge.note("[ui] 日志分享失败：${t.message}")
            }
        }
    }

    MinimalBottomSheet(
        title = tr(lang, "运行日志", "Runtime logs") + " (${logs.size})",
        onDismiss = onDismiss,
        actions = {
            TextButton(
                onClick = {
                    val text = EngineBridge.logsText()
                    if (text.isBlank()) return@TextButton
                    val cm = ctx.getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager
                    cm?.setPrimaryClip(ClipData.newPlainText("xhwarp log", text))
                    EngineBridge.note("[ui] 日志已复制（${text.lineSequence().count()} 行）")
                },
                contentPadding = PaddingValues(horizontal = 10.dp),
            ) {
                Icon(Icons.Filled.ContentCopy, null, modifier = Modifier.size(15.dp))
                Spacer(Modifier.width(4.dp))
                Text(tr(lang, "复制", "Copy"), style = MaterialTheme.typography.labelLarge)
            }
            TextButton(
                onClick = shareLogs,
                contentPadding = PaddingValues(horizontal = 10.dp),
            ) {
                Icon(Icons.Filled.Share, null, modifier = Modifier.size(15.dp))
                Spacer(Modifier.width(4.dp))
                Text(tr(lang, "分享", "Share"), style = MaterialTheme.typography.labelLarge)
            }
        },
    ) {
        val visibleLogs = remember(logs) { logs.takeLast(HOME_LOG_TAIL).reversed() }
        LazyColumn(
            modifier = Modifier
                .fillMaxWidth()
                .heightIn(min = 180.dp, max = 440.dp)
                .padding(horizontal = 16.dp)
                .clip(RoundedCornerShape(AppRadius.Control))
                .background(MaterialTheme.colorScheme.surfaceVariant.copy(alpha = 0.6f)),
            contentPadding = PaddingValues(12.dp),
        ) {
            if (visibleLogs.isEmpty()) {
                item(key = "empty") {
                    Text(
                        tr(lang, "暂无日志", "No logs"),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            } else {
                items(visibleLogs) { line ->
                    Text(
                        line,
                        style = MaterialTheme.typography.bodySmall.copy(
                            fontFamily = FontFamily.Monospace,
                            fontSize = 11.sp,
                            lineHeight = 16.sp,
                        ),
                        color = if (line.contains("失败") || line.contains("错误") || line.contains("未启用")) {
                            MaterialTheme.colorScheme.error
                        } else {
                            MaterialTheme.colorScheme.onSurfaceVariant
                        },
                        modifier = Modifier.padding(vertical = 1.5.dp),
                    )
                }
            }
        }
    }
}

private fun logStamp(): String =
    SimpleDateFormat("yyyyMMdd-HHmmss", Locale.US).format(Date())

private fun statusTitle(s: VpnState, lang: String): String = when {
    s.isConnected -> tr(lang, "已连接", "Connected")
    s.isBusy -> tr(lang, "连接中…", "Connecting…")
    s.state == "error" -> tr(lang, "连接失败", "Connection failed")
    else -> tr(lang, "点击连接", "Tap to connect")
}

private fun pingLabel(bars: Int, connected: Boolean, lang: String): String = when {
    !connected -> tr(lang, "未连接", "Offline")
    bars >= 4 -> tr(lang, "极佳", "Great")
    bars == 3 -> tr(lang, "良好", "Good")
    bars == 2 -> tr(lang, "一般", "Fair")
    bars == 1 -> tr(lang, "较差", "Poor")
    else -> tr(lang, "测量中…", "Testing…")
}
