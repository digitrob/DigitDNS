package com.digitrob.digitdns.core.network

import com.digitrob.digitdns.data.FilteringRepository
import com.jakewharton.retrofit2.converter.kotlinx.serialization.asConverterFactory
import kotlinx.coroutines.test.runTest
import kotlinx.serialization.json.Json
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test
import retrofit2.Retrofit

/** The v3 filtering paths and the status document the roster consumes. */
class FilteringApiTest {

    private lateinit var server: MockWebServer
    private lateinit var repo: FilteringRepository

    @Before
    fun setUp() {
        server = MockWebServer()
        server.start()
        val json = Json { ignoreUnknownKeys = true; explicitNulls = false }
        val client = OkHttpClient.Builder().addInterceptor(ApiExceptionInterceptor(Reachability())).build()
        val api = Retrofit.Builder()
            .baseUrl(server.url("/"))
            .client(client)
            .addConverterFactory(json.asConverterFactory("application/json".toMediaType()))
            .build()
            .create(FilteringApi::class.java)
        repo = FilteringRepository(api)
    }

    @After
    fun tearDown() = server.shutdown()

    @Test
    fun statusParsesSettingsListsPresetsAndCounts() = runTest {
        server.enqueue(
            MockResponse().setResponseCode(200).setBody(
                """
                {
                  "settings": {"enabled": true, "block_mode": "null_ip", "block_ttl": 10,
                               "update_interval_hours": 24, "allowlist": null},
                  "lists": [
                    {"id": "l1", "name": "HaGeZi Pro", "preset_id": "hagezi-pro",
                     "enabled": true, "domain_count": 247757, "rule_count": 247757,
                     "allowed_count": 0, "skipped": 0, "last_updated": "2026-11-04T15:01:16Z"}
                  ],
                  "presets": [
                    {"id": "hagezi-pro", "name": "HaGeZi Pro", "group": "base",
                     "url": "https://example.com/pro.txt", "homepage": "https://example.com",
                     "license": "GPL-3.0", "recommended": true, "base": true}
                  ],
                  "preset_counts": [
                    {"preset_id": "hagezi-light", "domain_count": 80509, "last_error": ""}
                  ],
                  "preset_counts_running": true,
                  "total_rules": 247757,
                  "total_domains": 247757,
                  "updating": []
                }
                """.trimIndent(),
            ),
        )

        val status = repo.status()

        assertEquals(true, status.settings.enabled)
        assertNull(status.settings.allowlist)
        assertEquals(1, status.lists.size)
        assertEquals("hagezi-pro", status.lists.first().presetId)
        assertEquals(247757, status.lists.first().domainCount)
        assertEquals("base", status.presets.first().group)
        assertEquals(80509, status.presetCounts.first().domainCount)
        assertEquals(true, status.presetCountsRunning)
        assertEquals(247757, status.totalDomains)
    }

    @Test
    fun addPresetPostsTheId() = runTest {
        server.enqueue(
            MockResponse().setResponseCode(200).setBody("""{"added":[],"skipped":[],"failed":[]}"""),
        )

        repo.addPreset("hagezi-pro")

        val request = server.takeRequest()
        assertEquals("/filtering/presets", request.path)
        assertEquals("""{"ids":["hagezi-pro"]}""", request.body.readUtf8())
    }

    @Test
    fun enableUsesPatchAndTheEnabledBody() = runTest {
        server.enqueue(MockResponse().setResponseCode(200).setBody("""{"success":true}"""))

        repo.setEnabled("l1", false)

        val request = server.takeRequest()
        assertEquals("PATCH", request.method)
        assertEquals("/filtering/lists/l1", request.path)
        assertEquals("""{"enabled":false}""", request.body.readUtf8())
    }

    @Test
    fun deleteAndUpdateUseTheItemRoutes() = runTest {
        server.enqueue(MockResponse().setResponseCode(200).setBody("""{"success":true}"""))
        server.enqueue(MockResponse().setResponseCode(200).setBody("""{"success":true}"""))

        repo.delete("l1")
        repo.update("l1")

        val delete = server.takeRequest()
        assertEquals("DELETE", delete.method)
        assertEquals("/filtering/lists/l1", delete.path)

        val update = server.takeRequest()
        assertEquals("POST", update.method)
        assertEquals("/filtering/lists/l1/update", update.path)
    }

    @Test
    fun saveSettingsSendsEveryFieldEvenWhenTheValueIsTheDefault() = runTest {
        server.enqueue(MockResponse().setResponseCode(200).setBody("""{"settings":{},"lists":[],"presets":[]}"""))

        repo.saveSettings(FilteringSettingsRequest(true, "null_ip", 15, 24, emptyList(), ""))

        val request = server.takeRequest()
        assertEquals("/filtering/settings", request.path)
        assertEquals(
            """{"enabled":true,"block_mode":"null_ip","block_ttl":15,"update_interval_hours":24,"allowlist":[],"custom_rules":""}""",
            request.body.readUtf8(),
        )
    }

    @Test
    fun addListSendsUploadedContent() = runTest {
        server.enqueue(
            MockResponse().setResponseCode(200).setBody(
                """{"id":"new","name":"Uploaded","url":"","homepage":"","license":"","enabled":true}""",
            ),
        )

        repo.addList("Uploaded", "", "", "0.0.0.0 ads.example\n")

        val request = server.takeRequest()
        assertEquals("/filtering/lists", request.path)
        val body = request.body.readUtf8()
        assertTrue(body.contains("\"name\":\"Uploaded\""))
        assertTrue(body.contains("\"content\":\"0.0.0.0 ads.example\\n\""))
    }

    @Test
    fun ruleTestAcceptsTheOldFourFieldPayload() = runTest {
        server.enqueue(
            MockResponse().setResponseCode(200).setBody(
                """{"domain":"ads.example","action":"BLOCK","rule":"Filter list: EasyList","pattern":"ads.example"}""",
            ),
        )

        val result = repo.testRule("ads.example")

        assertEquals("/filter/test?domain=ads.example&qtype=A", server.takeRequest().path)
        assertEquals("BLOCK", result.action)
        assertEquals("Filter list: EasyList", result.rule)
        assertEquals("ads.example", result.pattern)
        assertEquals("", result.source)
        assertEquals("", result.qtype)
        assertTrue(result.engine)
        assertTrue(result.matches.isEmpty())
        assertEquals("", result.conflict)
    }

    @Test
    fun ruleTestParsesOrderedMatchesAndDecisionDetails() = runTest {
        server.enqueue(
            MockResponse().setResponseCode(200).setBody(
                """
                {
                  "domain":"ads.example","action":"DIRECT","rule":"Custom Direct",
                  "pattern":"ads.example","source":"custom","qtype":"A","engine":true,
                  "custom_record":"1.2.3.4",
                  "allow_source":"custom","allow_pattern":"ads.example",
                  "suppressed_source":"Blocklist: EasyList","suppressed_pattern":"ads.example",
                  "conflict":"rewrite ignored for proxied name",
                  "matches":[
                    {"action":"DIRECT","rule":"Custom Direct","pattern":"ads.example","source":"custom","priority":100},
                    {"action":"BLOCK","rule":"Custom Block","pattern":"*.example","source":"custom","priority":80}
                  ]
                }
                """.trimIndent(),
            ),
        )

        val result = repo.testRule("ads.example")

        assertEquals("custom", result.source)
        assertEquals("A", result.qtype)
        assertEquals("1.2.3.4", result.customRecord)
        assertEquals("custom", result.allowSource)
        assertEquals("ads.example", result.allowPattern)
        assertEquals("Blocklist: EasyList", result.suppressedSource)
        assertEquals("ads.example", result.suppressedPattern)
        assertEquals("rewrite ignored for proxied name", result.conflict)
        assertEquals(2, result.matches.size)
        assertEquals("Custom Direct", result.matches[0].rule)
        assertEquals(100, result.matches[0].priority)
        assertEquals("*.example", result.matches[1].pattern)
        assertEquals(80, result.matches[1].priority)
    }
}

/** Profiles, profile-only presets and allowlist sources share the v3 filtering surface. */
class FilteringProfilesApiTest {
    private lateinit var server: MockWebServer
    private lateinit var repo: FilteringRepository

    @Before
    fun setUp() {
        server = MockWebServer()
        server.start()
        val json = Json { ignoreUnknownKeys = true; explicitNulls = false }
        val client = OkHttpClient.Builder().addInterceptor(ApiExceptionInterceptor(Reachability())).build()
        val api = Retrofit.Builder()
            .baseUrl(server.url("/"))
            .client(client)
            .addConverterFactory(json.asConverterFactory("application/json".toMediaType()))
            .build()
            .create(FilteringApi::class.java)
        repo = FilteringRepository(api)
    }

    @After
    fun tearDown() = server.shutdown()

    @Test
    fun profilesParseProfilesListsPresetsAndSources() = runTest {
        server.enqueue(
            MockResponse().setResponseCode(200).setBody(
                """
                {
                  "profiles":[{
                    "id":"fp_kids","name":"Kids","description":"Family policy",
                    "enabled":true,"allow_only":true,"list_ids":["l1"],
                    "allowlist":["school.example"],"builtin":false,
                    "list_names":["Demo"],"assigned_users":2,"assigned_devices":1,
                    "allowlist_sources":[{"id":"al_1","owner":"fp_kids","name":"School",
                      "domains":["a.example","b.example"],"disabled":false}]
                  }],
                  "lists":[{"id":"l1","name":"Demo","enabled":true,"domain_count":3}],
                  "presets":[{"id":"hagezi-pro","name":"HaGeZi Pro","group":"base"}]
                }
                """.trimIndent(),
            ),
        )

        val data = repo.profiles()

        assertEquals("/filtering/profiles", server.takeRequest().path)
        assertEquals("fp_kids", data.profiles.single().id)
        assertEquals(true, data.profiles.single().allowOnly)
        assertEquals("School", data.profiles.single().allowlistSources.single().name)
        assertEquals(3, data.lists.single().domainCount)
        assertEquals("hagezi-pro", data.presets.single().id)
    }

    @Test
    fun saveProfileSendsListPresetAndAllowlistSelections() = runTest {
        server.enqueue(
            MockResponse().setResponseCode(200).setBody(
                """{"profile":{"id":"fp_kids","name":"Kids"},"added_lists":[]}""",
            ),
        )

        repo.saveProfile(
            FilterProfileSaveRequest(
                id = "fp_kids",
                name = "Kids",
                description = "Family",
                enabled = true,
                allowOnly = false,
                listIds = listOf("l1"),
                presetIds = listOf("hagezi-pro"),
                allowlist = listOf("school.example"),
            ),
        )

        val request = server.takeRequest()
        assertEquals("/filtering/profiles", request.path)
        val body = request.body.readUtf8()
        assertTrue(body.contains("\"id\":\"fp_kids\""))
        assertTrue(body.contains("\"enabled\":true"))
        assertTrue(body.contains("\"allow_only\":false"))
        assertTrue(body.contains("\"list_ids\":[\"l1\"]"))
        assertTrue(body.contains("\"preset_ids\":[\"hagezi-pro\"]"))
        assertTrue(body.contains("\"allowlist\":[\"school.example\"]"))
    }

    @Test
    fun allowlistImportToggleAndDeleteUseTheirRoutes() = runTest {
        server.enqueue(
            MockResponse().setResponseCode(200).setBody(
                """{"source":{"id":"al_1","name":"School"},"stats":{"parsed":2,"skipped":0}}""",
            ),
        )
        server.enqueue(MockResponse().setResponseCode(200).setBody("""{"enabled":false}"""))
        server.enqueue(MockResponse().setResponseCode(200).setBody("""{"deleted":true}"""))

        repo.importAllowlist("fp_kids", "School", "a.example\nb.example\n")
        repo.setAllowlistEnabled("al_1", false)
        repo.deleteAllowlist("al_1")

        val imported = server.takeRequest()
        assertEquals("/filtering/allowlist/import", imported.path)
        val importedBody = imported.body.readUtf8()
        assertTrue(importedBody.contains("\"profile_id\":\"fp_kids\""))
        assertTrue(importedBody.contains("\"name\":\"School\""))

        val toggled = server.takeRequest()
        assertEquals("/filtering/allowlist/toggle", toggled.path)
        assertEquals("""{"id":"al_1","enabled":false}""", toggled.body.readUtf8())

        val deleted = server.takeRequest()
        assertEquals("/filtering/allowlist/delete", deleted.path)
        assertEquals("""{"id":"al_1"}""", deleted.body.readUtf8())
    }

    @Test
    fun addListCanTargetAProfile() = runTest {
        server.enqueue(
            MockResponse().setResponseCode(200).setBody("""{"id":"new","name":"Uploaded"}"""),
        )

        repo.addList("Uploaded", "", "", "ads.example\n", profileId = "fp_kids")

        val body = server.takeRequest().body.readUtf8()
        assertTrue(body.contains("\"profile_id\":\"fp_kids\""))
    }
}
