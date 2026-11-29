# gomobile 生成的类由 JNI 反向引用，名字不能被改。
-keep class com.xiaohe.engine.** { *; }
-keep interface com.xiaohe.engine.** { *; }
-keepclassmembers class com.xiaohe.engine.** { *; }

# Go 运行时通过 JNI 回调 LogSink / Protector / TunProvider / RegionProbeSink，
# 实现类（含匿名/内部类）不能改名删方法。
-keepclassmembers class * implements com.xiaohe.engine.LogSink {
    public void onLog(java.lang.String);
}
-keep class com.xiaohe.vpn.** { *; }
-keepclassmembers class com.xiaohe.vpn.** { *; }

# Compose / kotlinx 等 androidx 规则由 AGR 自带；这里只兜底本项目特有结构。
