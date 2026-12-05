plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
    id("org.jetbrains.kotlin.plugin.compose")
}

android {
    namespace = "com.xiaohe.vpn"
    compileSdk = 35

    defaultConfig {
        applicationId = "com.xiaohe.vpn"
        minSdk = 24          // 与 gomobile 的 -androidapi 24 对齐
        targetSdk = 35
        // 每次改图标/名字都往上加：启动器（尤其 MIUI）会按 包名+versionCode
        // 缓存图标，版本号不变时覆盖安装会继续显示旧图标。
        // 规矩（见 docs/pitfalls.md 第 5 节）：每轮改动都要 +1，并在版本说明里写清这一版
        // 相对上一版变/没变什么。启动器按「包名 + versionCode」缓存图标，不递增会显示旧图标。
        versionCode = 117
        versionName = "0.2.114"

        // 只出 arm64 + arm。x86_64 仅在模拟器上有意义，需要额外跑一次
        // gomobile bind -target=android/amd64 并放入 libs/。
        ndk {
            // 只保留 64 位（arm64-v8a）。
        //
        // 引擎现在内嵌 mihomo 内核，每个 ABI 的 libgojni.so 都在 70 MB 以上；
        // 同时打两份就是 150 MB+。而且从 0.2.41 起 build-engine.ps1 只产出
        // android/arm64 —— 保留 armeabi-v7a 只会得到一个「装上就崩」的 32 位包。
        abiFilters += listOf("arm64-v8a")
        }
    }

    buildFeatures {
        compose = true
        // 「关于 / 更新」页要显示版本号与包名，它们由 AGP 生成的 BuildConfig 提供。
        // AGP 8 起 buildConfig 默认是关的，不开就编译不过。
        buildConfig = true
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    kotlinOptions {
        jvmTarget = "17"
    }

    packaging {
        resources.excludes += setOf("/META-INF/{AL2.0,LGPL2.1}", "/META-INF/DEPENDENCIES")
    }

    buildTypes {
        debug {
            // 0.2.68 起给 debug 也开 R8：dex 从 42.6 MB 压到 ~12 MB。
            // 42MB 的大头是未压缩的 Compose / androidx 库代码，R8 收益全在这；
            // 我们自己的类全部 keep（见 proguard-rules.pro），gomobile 的 JNI
            // 绑定与 Go 回调不受影响。
            // 注意：R8 对 debuggable=true 的构建**自动禁用所有优化**（构建时
            // 有 WARNING），所以这里必须显式关掉 debuggable —— 我们从不
            // attach 调试器，关掉没有副作用。
            isDebuggable = false
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
        }
        release {
            // 引擎是 Go 编译的原生库，R8 不参与；Kotlin 侧等真机验证 debug 混淆
            // 无副作用后再同步打开。
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
        }
    }
}

/**
 * 产物名统一成 `xehn-<版本号>.apk`（用户要求：包名就叫 xehn + 版本号）。
 *
 * 用 androidComponents 而不是老的 applicationVariants —— AGP 8 里后者已经废弃，
 * 而且变体输出必须通过 VariantOutputImpl 改名，改目录名是不生效的。
 */
private val buildVersionName: String = android.defaultConfig.versionName ?: "0.0.0"

androidComponents {
    onVariants { variant ->
        variant.outputs.forEach { output ->
            (output as? com.android.build.api.variant.impl.VariantOutputImpl)
                ?.outputFileName
                ?.set("xehn-$buildVersionName.apk")
        }
    }
}

dependencies {
    // gomobile 产物。用 tools/build-engine.ps1 生成；没有它时 Kotlin 里的
    // com.xiaohe.engine.* 会编译不过 —— 这是正常的，先生成再构建。
    implementation(files("libs/engine.aar"))

    implementation("androidx.core:core-ktx:1.13.1")
    implementation("androidx.activity:activity-compose:1.9.3")
    implementation("androidx.lifecycle:lifecycle-runtime-compose:2.8.7")

    implementation(platform("androidx.compose:compose-bom:2024.10.01"))
    implementation("androidx.compose.ui:ui")
    implementation("androidx.compose.ui:ui-tooling-preview")
    implementation("androidx.compose.material3:material3")
    implementation("androidx.compose.material:material-icons-extended")
    // 订阅导入：二维码扫描（自带 CaptureActivity 与 CameraX 预览，无需自写相机）
    implementation("com.journeyapps:zxing-android-embedded:4.3.0")
    debugImplementation("androidx.compose.ui:ui-tooling")
}
