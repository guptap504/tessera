package io.tessera.drive

object TesseraBridge {
    init {
        System.loadLibrary("tessera")
    }

    @JvmStatic
    external fun startServer(dataDir: String): Int

    @JvmStatic
    external fun stopServer()

    @JvmStatic
    external fun lastError(): String

    @JvmStatic
    external fun downloadVerifiedApkUpdate(destPath: String): String
}
