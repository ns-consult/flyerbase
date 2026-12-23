plugins {
    id("com.android.library") version "8.13.2"
}

android {
    namespace = "dev.flyerbase.smoke"
    compileSdk = 36
    defaultConfig { minSdk = 24 }
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    testOptions.unitTests.isIncludeAndroidResources = true
}

dependencies {
    testImplementation(platform("com.google.firebase:firebase-bom:35.3.0"))
    testImplementation("com.google.firebase:firebase-firestore")
    testImplementation("org.robolectric:robolectric:4.18.1")
    testImplementation("androidx.test:core:1.7.0")
    testImplementation("junit:junit:4.13.2")
}

tasks.withType<Test>().configureEach {
    // Results depend on the endpoint, which Gradle can't see.
    outputs.upToDateWhen { false }
    testLogging {
        events("passed", "failed", "skipped")
        exceptionFormat = org.gradle.api.tasks.testing.logging.TestExceptionFormat.FULL
    }
}
