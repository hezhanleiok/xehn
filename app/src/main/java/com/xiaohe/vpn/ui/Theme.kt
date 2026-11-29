package com.xiaohe.vpn.ui

import android.app.Activity
import android.content.Context
import android.content.ContextWrapper
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Shapes
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.SideEffect
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.unit.dp
import androidx.core.view.WindowCompat

/**
 * 极简浅色/深色主题令牌：冷灰底 + 纯白分组容器 + 清澈蓝主色 + 翠绿连接态。
 * 故意不用 Android 12 动态取色，保证视觉统一干净。
 */
object AppRadius {
    val Card = 18.dp
    val Control = 12.dp
    val Sheet = 24.dp
    val Pill = 999.dp
}

private val LightScheme = lightColorScheme(
    primary = Color(0xFF2563EB),
    onPrimary = Color.White,
    primaryContainer = Color(0xFFEFF4FF),
    onPrimaryContainer = Color(0xFF1D4ED8),
    secondary = Color(0xFF0EA5E9),
    onSecondary = Color.White,
    secondaryContainer = Color(0xFFE0F2FE),
    onSecondaryContainer = Color(0xFF0369A1),
    tertiary = Color(0xFF10B981),
    onTertiary = Color.White,
    tertiaryContainer = Color(0xFFECFDF5),
    onTertiaryContainer = Color(0xFF047857),
    background = Color(0xFFF6F7FB),
    onBackground = Color(0xFF111827),
    surface = Color.White,
    onSurface = Color(0xFF111827),
    surfaceVariant = Color(0xFFEEF1F7),
    onSurfaceVariant = Color(0xFF64748B),
    outline = Color(0xFFD5DCE6),
    outlineVariant = Color(0xFFECEFF5),
    error = Color(0xFFDC2626),
    onError = Color.White,
    errorContainer = Color(0xFFFEF2F2),
    onErrorContainer = Color(0xFFB91C1C),
)

private val DarkScheme = darkColorScheme(
    primary = Color(0xFF60A5FA),
    onPrimary = Color(0xFF091B3A),
    primaryContainer = Color(0xFF1A2F5A),
    onPrimaryContainer = Color(0xFFDBEAFE),
    secondary = Color(0xFF38BDF8),
    onSecondary = Color(0xFF082433),
    secondaryContainer = Color(0xFF133349),
    onSecondaryContainer = Color(0xFFBAE6FD),
    tertiary = Color(0xFF34D399),
    onTertiary = Color(0xFF062C20),
    tertiaryContainer = Color(0xFF0F3B2E),
    onTertiaryContainer = Color(0xFFA7F3D0),
    background = Color(0xFF0E131D),
    onBackground = Color(0xFFF1F5F9),
    surface = Color(0xFF161E2C),
    onSurface = Color(0xFFF1F5F9),
    surfaceVariant = Color(0xFF202A3C),
    onSurfaceVariant = Color(0xFF94A3B8),
    outline = Color(0xFF334155),
    outlineVariant = Color(0xFF243044),
    error = Color(0xFFF87171),
    onError = Color(0xFF450A0A),
    errorContainer = Color(0xFF451A1A),
    onErrorContainer = Color(0xFFFECACA),
)

private val AppShapes = Shapes(
    small = RoundedCornerShape(10.dp),
    medium = RoundedCornerShape(14.dp),
    large = RoundedCornerShape(18.dp),
    extraLarge = RoundedCornerShape(24.dp),
)

@Composable
fun XiaoheTheme(themeMode: String = "light", content: @Composable () -> Unit) {
    val dark = when (themeMode) {
        "dark" -> true
        "auto" -> isSystemInDarkTheme()
        else -> false
    }

    val view = LocalView.current
    if (!view.isInEditMode) {
        SideEffect {
            val window = view.context.findActivity()?.window ?: return@SideEffect
            WindowCompat.getInsetsController(window, view).apply {
                isAppearanceLightStatusBars = !dark
                isAppearanceLightNavigationBars = !dark
            }
        }
    }

    MaterialTheme(
        colorScheme = if (dark) DarkScheme else LightScheme,
        shapes = AppShapes,
        content = content,
    )
}

/** Compose 拿到的 Context 常常是包装过的，必须一路拆到 Activity 才能拿到 window。 */
private tailrec fun Context.findActivity(): Activity? = when (this) {
    is Activity -> this
    is ContextWrapper -> baseContext.findActivity()
    else -> null
}
