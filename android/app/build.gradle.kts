import java.io.File

plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

fun parseVersionName(): String {
    val raw = System.getenv("TESSERA_VERSION_NAME")?.trim().orEmpty()
    if (raw.isEmpty()) return "0.3.1-dev"
    return raw.removePrefix("v").removePrefix("V")
}

fun parseVersionCode(verName: String): Int {
    System.getenv("TESSERA_VERSION_CODE")?.trim()?.toIntOrNull()?.let {
        if (it > 0) return it
    }
    val clean = verName.substringBefore("-").substringBefore("+")
    val parts = clean.split(".")
    if (parts.size >= 2) {
        val major = parts[0].toIntOrNull() ?: 0
        val minor = parts[1].toIntOrNull() ?: 0
        val patch = if (parts.size >= 3) (parts[2].toIntOrNull() ?: 0) else 0
        val computed = major * 10000 + minor * 100 + patch
        if (computed > 0) return computed
    }
    return 1
}

val resolvedVersionName = parseVersionName()
val resolvedVersionCode = parseVersionCode(resolvedVersionName)

val ksPath = System.getenv("ANDROID_KEYSTORE_PATH")?.trim().orEmpty()
val ksPass = System.getenv("ANDROID_KEYSTORE_PASSWORD")?.trim().orEmpty()
val keyAliasEnv = System.getenv("ANDROID_KEY_ALIAS")?.trim().orEmpty()
val keyPassEnv = System.getenv("ANDROID_KEY_PASSWORD")?.trim().orEmpty()
val hasReleaseKeystore = ksPath.isNotEmpty() && File(ksPath).exists() && ksPass.isNotEmpty() && keyAliasEnv.isNotEmpty()

android {
    namespace = "io.tessera.drive"
    compileSdk = 35

    defaultConfig {
        applicationId = "io.tessera.drive"
        minSdk = 26
        targetSdk = 35
        versionCode = resolvedVersionCode
        versionName = resolvedVersionName

        ndk {
            abiFilters += listOf("arm64-v8a")
        }
    }

    signingConfigs {
        if (hasReleaseKeystore) {
            create("release") {
                storeFile = File(ksPath)
                storePassword = ksPass
                keyAlias = keyAliasEnv
                keyPassword = keyPassEnv.ifEmpty { ksPass }
            }
        }
    }

    buildTypes {
        release {
            isMinifyEnabled = false
            isShrinkResources = false
            signingConfig = if (hasReleaseKeystore) {
                signingConfigs.getByName("release")
            } else {
                signingConfigs.getByName("debug")
            }
            proguardFiles(
                getDefaultProguardFile("proguard-android-optimize.txt"),
                "proguard-rules.pro"
            )
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    kotlinOptions {
        jvmTarget = "17"
    }

    packaging {
        jniLibs {
            useLegacyPackaging = false
        }
    }
}

dependencies {
    implementation("androidx.core:core-ktx:1.13.1")
    implementation("androidx.activity:activity-ktx:1.9.3")
    implementation("androidx.browser:browser:1.8.0")
}
