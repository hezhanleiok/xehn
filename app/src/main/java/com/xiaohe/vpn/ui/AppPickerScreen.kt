package com.xiaohe.vpn.ui

import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.statusBarsPadding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Clear
import androidx.compose.material.icons.filled.Search
import androidx.compose.material3.Checkbox
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.OutlinedTextFieldDefaults
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import com.xiaohe.vpn.tr

/** 一个可勾选的应用。 */
data class InstalledApp(val pkg: String, val label: String)

fun loadLaunchableApps(ctx: Context): List<InstalledApp> {
    val pm = ctx.packageManager
    val intent = Intent(Intent.ACTION_MAIN).addCategory(Intent.CATEGORY_LAUNCHER)
    val resolved = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
        pm.queryIntentActivities(intent, PackageManager.ResolveInfoFlags.of(0L))
    } else {
        @Suppress("DEPRECATION")
        pm.queryIntentActivities(intent, 0)
    }
    val seen = HashSet<String>()
    val out = ArrayList<InstalledApp>(resolved.size)
    for (ri in resolved) {
        val pkg = ri.activityInfo?.packageName ?: continue
        if (pkg == ctx.packageName) continue
        if (!seen.add(pkg)) continue
        val label = try {
            ri.loadLabel(pm).toString()
        } catch (_: Throwable) {
            pkg
        }
        out.add(InstalledApp(pkg, label.ifBlank { pkg }))
    }
    return out.sortedBy { it.label.lowercase() }
}

fun parsePackageList(raw: String): Set<String> =
    raw.split(',', ' ', '\n').map { it.trim() }.filter { it.isNotEmpty() }.toSet()

fun formatPackageList(pkgs: Collection<String>): String =
    pkgs.sorted().joinToString(",")

/**
 * 分应用选择页：极简搜索栏 + 计数胶囊 + 分组风格列表。
 */
@Composable
fun AppPickerScreen(
    initial: Set<String>,
    lang: String = "zh",
    onApply: (Set<String>) -> Unit,
    onBack: () -> Unit,
) {
    val ctx = LocalContext.current
    val apps = remember { loadLaunchableApps(ctx) }
    var selected by remember { mutableStateOf(initial) }
    var query by remember { mutableStateOf("") }

    val shown = remember(apps, query) {
        val q = query.trim().lowercase()
        if (q.isEmpty()) apps
        else apps.filter { it.label.lowercase().contains(q) || it.pkg.lowercase().contains(q) }
    }

    Column(
        modifier = Modifier
            .fillMaxSize()
            .background(MaterialTheme.colorScheme.background)
            .statusBarsPadding()
            .navigationBarsPadding(),
    ) {
        MinimalTopBar(
            title = tr(lang, "选择应用", "Select apps"),
            backLabel = tr(lang, "返回", "Back"),
            onBack = onBack,
            actions = {
                TextButton(onClick = { onApply(selected) }) {
                    Text(
                        tr(lang, "保存", "Save"),
                        fontWeight = FontWeight.SemiBold,
                    )
                }
            },
        )

        OutlinedTextField(
            value = query,
            onValueChange = { query = it },
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 16.dp),
            singleLine = true,
            leadingIcon = {
                Icon(
                    Icons.Filled.Search,
                    contentDescription = null,
                    modifier = Modifier.size(18.dp),
                    tint = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            },
            trailingIcon = {
                if (query.isNotEmpty()) {
                    IconButton(onClick = { query = "" }, modifier = Modifier.size(32.dp)) {
                        Icon(Icons.Filled.Clear, contentDescription = null, modifier = Modifier.size(16.dp))
                    }
                }
            },
            placeholder = { Text(tr(lang, "搜索应用名或包名", "Search name or package")) },
            shape = RoundedCornerShape(AppRadius.Control),
            colors = OutlinedTextFieldDefaults.colors(
                unfocusedBorderColor = MaterialTheme.colorScheme.outlineVariant,
                focusedBorderColor = MaterialTheme.colorScheme.primary,
                unfocusedContainerColor = MaterialTheme.colorScheme.surface,
                focusedContainerColor = MaterialTheme.colorScheme.surface,
            ),
            textStyle = MaterialTheme.typography.bodyMedium,
        )

        Row(
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 16.dp, vertical = 8.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            StatusPill(
                text = tr(lang, "已选 ${selected.size} / ${apps.size}", "${selected.size} / ${apps.size}"),
                containerColor = MaterialTheme.colorScheme.primaryContainer,
                contentColor = MaterialTheme.colorScheme.onPrimaryContainer,
            )
            Spacer(Modifier.weight(1f))
            TextButton(onClick = { selected = selected + shown.map { it.pkg } }) {
                Text(tr(lang, "全选当前", "Select all"), style = MaterialTheme.typography.labelLarge)
            }
            TextButton(onClick = { selected = emptySet() }) {
                Text(tr(lang, "清空", "Clear"), style = MaterialTheme.typography.labelLarge)
            }
        }

        if (apps.isEmpty()) {
            GroupedCard(modifier = Modifier.padding(horizontal = 16.dp)) {
                Text(
                    tr(
                        lang,
                        "未获取到应用列表，请检查「读取应用列表」权限。",
                        "Cannot load installed apps. Check app list permission.",
                    ),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.error,
                    modifier = Modifier.padding(16.dp),
                )
            }
        }

        LazyColumn(
            modifier = Modifier
                .fillMaxSize()
                .padding(horizontal = 16.dp),
        ) {
            itemsIndexed(shown, key = { _, app -> app.pkg }) { idx, app ->
                val checked = app.pkg in selected
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .background(MaterialTheme.colorScheme.surface)
                        .clickable {
                            selected = if (checked) selected - app.pkg else selected + app.pkg
                        }
                        .padding(horizontal = 10.dp, vertical = 6.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Checkbox(
                        checked = checked,
                        onCheckedChange = { on ->
                            selected = if (on) selected + app.pkg else selected - app.pkg
                        },
                    )
                    Spacer(Modifier.width(4.dp))
                    Column(Modifier.weight(1f)) {
                        Text(
                            app.label,
                            style = MaterialTheme.typography.bodyMedium,
                            fontWeight = if (checked) FontWeight.SemiBold else FontWeight.Normal,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                        Text(
                            app.pkg,
                            style = MaterialTheme.typography.labelSmall.copy(
                                fontFamily = FontFamily.Monospace,
                            ),
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                    }
                }
                if (idx < shown.lastIndex) {
                    RowDivider(indent = 16.dp)
                }
            }
            item { Spacer(Modifier.height(24.dp)) }
        }
    }
}

fun encodeSelectedApps(pkgs: Set<String>): String = formatPackageList(pkgs)
