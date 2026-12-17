-keep class io.tessera.drive.TesseraBridge { *; }
-keepclassmembers class * {
    @android.webkit.JavascriptInterface <methods>;
}
