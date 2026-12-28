plugins {
    kotlin("jvm") version "2.5.0"
    `java-library`
    `maven-publish`
}

group = "com.muninndb"
version = "0.1.0"

repositories {
    mavenCentral()
}

dependencies {
    api("com.squareup.okhttp3:okhttp:5.5.1")
    api("com.google.code.gson:gson:2.15.0")
    api("org.jetbrains.kotlinx:kotlinx-coroutines-core:1.11.0")

    testImplementation("org.jetbrains.kotlin:kotlin-test-junit")
    testImplementation("com.squareup.okhttp3:mockwebserver:5.5.1")
    testImplementation("org.jetbrains.kotlinx:kotlinx-coroutines-test:1.11.0")
    testImplementation("junit:junit:4.13.2")
}

kotlin {
    jvmToolchain(11)
}

tasks.test {
    useJUnit()
}

publishing {
    publications {
        create<MavenPublication>("maven") {
            from(components["java"])
            pom {
                name.set("MuninnDB Kotlin SDK")
                description.set("Kotlin client for MuninnDB cognitive memory engine")
                url.set("https://github.com/scrypster/muninndb")
            }
        }
    }
}
