package com.digitrob.digitdns.ui.system

import com.digitrob.digitdns.core.network.AgentDto
import com.digitrob.digitdns.core.network.ApiException
import com.digitrob.digitdns.core.network.Problem
import com.digitrob.digitdns.core.network.RelayModeDto
import com.digitrob.digitdns.core.network.RelayModeResponse
import com.digitrob.digitdns.core.network.RelayModeTestResponse
import com.digitrob.digitdns.core.network.ServerUrlProvider
import com.digitrob.digitdns.data.AgentsRepository
import com.digitrob.digitdns.data.EgressesRepository
import com.digitrob.digitdns.data.RelayModeRepository
import com.digitrob.digitdns.data.RulesRepository
import com.digitrob.digitdns.domain.model.Connection
import com.digitrob.digitdns.domain.model.CreatedAgent
import com.digitrob.digitdns.domain.model.RelayAgentInfo
import com.digitrob.digitdns.domain.model.RuleLists
import com.digitrob.digitdns.domain.model.UpdatedAgent
import io.mockk.coEvery
import io.mockk.coVerify
import io.mockk.every
import io.mockk.mockk
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.test.StandardTestDispatcher
import kotlinx.coroutines.test.TestScope
import kotlinx.coroutines.test.advanceUntilIdle
import kotlinx.coroutines.test.resetMain
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.test.setMain
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test
import java.net.UnknownHostException
import java.time.Instant

/** The add/edit dialog makes one key choice: generate, paste, or leave unchanged. */
@OptIn(ExperimentalCoroutinesApi::class)
class RelayAgentsViewModelTest {

    private val dispatcher = StandardTestDispatcher()
    private lateinit var repository: AgentsRepository
    private lateinit var rulesRepository: RulesRepository
    private lateinit var egressesRepository: EgressesRepository
    private lateinit var relayModeRepository: RelayModeRepository
    private lateinit var serverUrlProvider: ServerUrlProvider

    @Before
    fun setUp() {
        // viewModelScope binds Dispatchers.Main, which does not exist on the JVM.
        Dispatchers.setMain(dispatcher)
        repository = mockk(relaxed = true)
        rulesRepository = mockk(relaxed = true)
        egressesRepository = mockk(relaxed = true)
        relayModeRepository = mockk(relaxed = true)
        serverUrlProvider = mockk(relaxed = true)
        every { serverUrlProvider.current() } returns Connection(
            host = "panel.example",
            port = 37586,
            adminPath = "secret-admin",
            label = "Home",
        )
        coEvery { repository.list() } returns emptyList()
        coEvery { rulesRepository.load() } returns RuleLists()
        coEvery { egressesRepository.list() } returns emptyList()
        coEvery { relayModeRepository.envelope() } returns RelayModeResponse()
    }

    @After
    fun tearDown() = Dispatchers.resetMain()

    private fun TestScope.viewModel(): RelayAgentsViewModel {
        val viewModel = RelayAgentsViewModel(
            repository,
            rulesRepository,
            egressesRepository,
            relayModeRepository,
            serverUrlProvider,
        )
        advanceUntilIdle() // init load
        return viewModel
    }

    private fun agent(id: String): RelayAgentInfo =
        RelayAgentInfo.from(AgentDto(id = id, name = "Frankfurt", country = "DE"))

    private fun relayHub(
        lastTestMs: Double = 0.0,
        lastTestError: String = "",
    ): RelayModeDto = RelayModeDto(
        id = "hub-1",
        name = "Other hub",
        hubUrl = "https://relay.example/abc",
        agentKeySet = true,
        lastTestMs = lastTestMs,
        lastTestError = lastTestError,
    )

    @Test
    fun blankAddKeyGeneratesAndRevealsOne() = runTest(dispatcher) {
        coEvery { repository.create("Frankfurt", "DE") } returns CreatedAgent(agent("a1"), "a1:new-secret")
        val viewModel = viewModel()

        viewModel.create(" Frankfurt ", "de", " ")
        advanceUntilIdle()

        coVerify(exactly = 1) { repository.create("Frankfurt", "DE") }
        coVerify(exactly = 0) { repository.importAgent(any(), any(), any()) }
        val state = viewModel.state.value
        assertEquals(1, state.agents.size)
        assertEquals("a1:new-secret", state.revealedKey?.key)
        assertTrue(state.message.orEmpty().contains("Give the agent its key"))
    }

    @Test
    fun pastedAddKeyImportsOnceWithoutCreatingASecondAgent() = runTest(dispatcher) {
        val imported = agent("shared-id")
        coEvery {
            repository.importAgent("Frankfurt", "DE", "shared-id:pasted-secret")
        } returns CreatedAgent(imported, "shared-id:pasted-secret")
        val viewModel = viewModel()

        viewModel.create("Frankfurt", "de", " shared-id:pasted-secret ")
        advanceUntilIdle()

        coVerify(exactly = 1) { repository.importAgent("Frankfurt", "DE", "shared-id:pasted-secret") }
        coVerify(exactly = 0) { repository.create(any(), any()) }
        val state = viewModel.state.value
        assertEquals(listOf("shared-id"), state.agents.map { it.id })
        assertNull(state.revealedKey)
        assertTrue(state.message.orEmpty().contains("using the pasted key"))
    }

    @Test
    fun malformedAddKeyDoesNotCallEitherWrite() = runTest(dispatcher) {
        val viewModel = viewModel()

        viewModel.create("Frankfurt", "de", "not-a-key")
        advanceUntilIdle()

        coVerify(exactly = 0) { repository.create(any(), any()) }
        coVerify(exactly = 0) { repository.importAgent(any(), any(), any()) }
        assertTrue(viewModel.state.value.error.orEmpty().contains("id:secret"))
    }

    @Test
    fun pastedEditKeyIsSentThroughAndRevealed() = runTest(dispatcher) {
        val replacement = agent("new-id")
        coEvery {
            repository.update("a1", "Frankfurt", "DE", "", "", false, "new-id:pasted-secret")
        } returns UpdatedAgent(replacement, "new-id:pasted-secret")
        val viewModel = viewModel()

        viewModel.update("a1", "Frankfurt", "de", "", "", false, " new-id:pasted-secret ")
        advanceUntilIdle()

        coVerify(exactly = 1) {
            repository.update("a1", "Frankfurt", "DE", "", "", false, "new-id:pasted-secret")
        }
        val state = viewModel.state.value
        // The pasted id may differ from the edited one; only the saved card remains.
        assertEquals(listOf("new-id"), state.agents.map { it.id })
        assertEquals("new-id:pasted-secret", state.revealedKey?.key)
        assertTrue(state.revealedKey?.rotated == true)
        assertTrue(state.message.orEmpty().contains("pasted key"))
    }

    @Test
    fun blankEditKeyKeepsTheCurrentKeyAndAnyRevealedKey() = runTest(dispatcher) {
        val unchanged = agent("a1")
        coEvery { repository.create("Frankfurt", "DE") } returns CreatedAgent(unchanged, "a1:generated-secret")
        coEvery { repository.update("a1", "Frankfurt", "DE", "", "", true, "") } returns UpdatedAgent(unchanged)
        val viewModel = viewModel()

        viewModel.create("Frankfurt", "de", "")
        advanceUntilIdle()
        val revealed = viewModel.state.value.revealedKey
        viewModel.update("a1", "Frankfurt", "de", "", "", true, "")
        advanceUntilIdle()

        coVerify(exactly = 1) { repository.update("a1", "Frankfurt", "DE", "", "", true, "") }
        assertEquals(revealed, viewModel.state.value.revealedKey)
        assertEquals("a1:generated-secret", revealed?.key)
    }

    @Test
    fun appliedLabelUsesTheCatalogueTimestampWhenNoRevisionIsReported() {
        val info = RelayAgentInfo.from(
            AgentDto(catalogueSyncedAt = Instant.now().minusSeconds(30).toString()),
        )
        assertTrue(info.syncLabel.contains("ago") || info.syncLabel == "just now")
    }

    @Test
    fun appliedLabelIsBlankWithoutAnyCatalogueEvidence() {
        val info = RelayAgentInfo.from(AgentDto(syncAgeSeconds = 0))
        assertEquals("—", info.syncLabel)
    }

    @Test
    fun copiedKeyIsAlwaysAvailableOnTheSavedCard() = runTest(dispatcher) {
        coEvery { repository.copyKey("a1") } returns "a1:full-secret"
        val viewModel = viewModel()

        viewModel.copyKey("a1")
        advanceUntilIdle()

        assertEquals("a1:full-secret", viewModel.state.value.clipboardText)
        coVerify(exactly = 1) { repository.copyKey("a1") }
        viewModel.consumeClipboard()
        assertNull(viewModel.state.value.clipboardText)
    }

    @Test
    fun relayHubTestStoresLatencyAndNeverCancelsWithTheScreen() = runTest(dispatcher) {
        val saved = RelayModeResponse(
            relayHubs = listOf(
                com.digitrob.digitdns.core.network.RelayModeDto(
                    id = "hub-1",
                    name = "Other hub",
                    hubUrl = "https://other.example/abc",
                    agentKeySet = true,
                ),
            ),
        )
        coEvery { relayModeRepository.envelope() } returns saved
        val hubId = saved.relayHubs.single().id
        coEvery { relayModeRepository.testHub(hubId) } returns RelayModeTestResponse(ok = true, latencyMs = 42.5)

        val viewModel = viewModel()
        viewModel.testRelayHub(hubId)
        advanceUntilIdle()

        assertEquals(42.5, viewModel.state.value.relayTests[hubId]?.latencyMs)
        coVerify(exactly = 1) { relayModeRepository.testHub(hubId) }
    }

    @Test
    fun copiedRelayHubKeyComesFromTheWriteOnlyEndpoint() = runTest(dispatcher) {
        coEvery { relayModeRepository.copyKey("hub-1") } returns "hub-id:full-secret"
        val viewModel = viewModel()

        viewModel.copyRelayHubKey("hub-1")
        advanceUntilIdle()

        assertEquals("hub-id:full-secret", viewModel.state.value.clipboardText)
        coVerify(exactly = 1) { relayModeRepository.copyKey("hub-1") }
    }

    @Test
    fun relayHubTestHidesContextCancellationFromTheOperator() = runTest(dispatcher) {
        coEvery { relayModeRepository.testHub("hub-1") } returns RelayModeTestResponse(
            error = "Get \"https://hub.example/agent/catalogue\": context canceled",
        )
        val viewModel = viewModel()

        viewModel.testRelayHub("hub-1")
        advanceUntilIdle()

        assertEquals(
            "The hub did not answer in time.",
            viewModel.state.value.relayTests["hub-1"]?.error,
        )
    }

    @Test
    fun unknownHostFailureIsScopedToTheHubAndNamesTheInstall() = runTest(dispatcher) {
        coEvery { relayModeRepository.envelope() } returns RelayModeResponse(relayHubs = listOf(relayHub()))
        coEvery { relayModeRepository.testHub("hub-1") } throws UnknownHostException(
            "Unable to resolve host \"relay.example\": No address associated with hostname",
        )
        val viewModel = viewModel()

        viewModel.testRelayHub("hub-1")
        advanceUntilIdle()

        val expected = "Home could not resolve the hub hostname relay.example. " +
            "Check the relay hub URL and DNS on Home."
        val state = viewModel.state.value
        assertEquals(expected, state.relayTests["hub-1"]?.error)
        assertEquals(expected, state.relayHubs.single().lastTestError)
        assertNull(state.error)
    }

    @Test
    fun missingHubRouteIsExplainedPerHub() = runTest(dispatcher) {
        coEvery { relayModeRepository.envelope() } returns RelayModeResponse(relayHubs = listOf(relayHub()))
        coEvery { relayModeRepository.testHub("hub-1") } throws ApiException(
            405,
            Problem(status = 405, title = "Method Not Allowed", detail = "method not allowed"),
        )
        val viewModel = viewModel()

        viewModel.testRelayHub("hub-1")
        advanceUntilIdle()

        assertEquals(
            "The hub test route is not available on this server; update the server to 5.15.1 or newer.",
            viewModel.state.value.relayTests["hub-1"]?.error,
        )
        assertNull(viewModel.state.value.error)
    }

    @Test
    fun refreshDoesNotClearAFailedHubTest() = runTest(dispatcher) {
        val hub = relayHub()
        coEvery { relayModeRepository.envelope() } returns RelayModeResponse(relayHubs = listOf(hub))
        coEvery { relayModeRepository.testHub("hub-1") } returns RelayModeTestResponse(
            error = "context deadline exceeded",
        )
        val viewModel = viewModel()
        viewModel.testRelayHub("hub-1")
        advanceUntilIdle()
        val shownError = viewModel.state.value.relayTests["hub-1"]?.error
        assertEquals("The hub did not answer in time.", shownError)

        coEvery { relayModeRepository.list() } returns listOf(hub.copy(lastTestError = ""))
        viewModel.refreshRelayMode()
        advanceUntilIdle()

        val refreshed = viewModel.state.value
        assertEquals(shownError, refreshed.relayTests["hub-1"]?.error)
        assertEquals(shownError, refreshed.relayHubs.single().lastTestError)
    }

    @Test
    fun successfulHubTestClearsTheErrorAndRefreshKeepsItsLatency() = runTest(dispatcher) {
        val hub = relayHub(lastTestError = "old failure")
        coEvery { relayModeRepository.envelope() } returns RelayModeResponse(relayHubs = listOf(hub))
        coEvery { relayModeRepository.testHub("hub-1") } returns RelayModeTestResponse(
            ok = true,
            latencyMs = 42.5,
        )
        val viewModel = viewModel()

        viewModel.testRelayHub("hub-1")
        advanceUntilIdle()

        val afterTest = viewModel.state.value
        assertEquals("", afterTest.relayTests["hub-1"]?.error.orEmpty())
        assertEquals("", afterTest.relayHubs.single().lastTestError)
        assertEquals(42.5, afterTest.relayHubs.single().lastTestMs, 0.001)

        coEvery { relayModeRepository.list() } returns listOf(hub.copy(lastTestMs = 0.0, lastTestError = ""))
        viewModel.refreshRelayMode()
        advanceUntilIdle()

        assertEquals(42.5, viewModel.state.value.relayHubs.single().lastTestMs, 0.001)
    }
}
