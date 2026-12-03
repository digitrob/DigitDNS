package com.digitrob.digitdns.ui.rules

import com.digitrob.digitdns.core.network.AllowlistSourceDto
import com.digitrob.digitdns.core.network.FilterListDto
import com.digitrob.digitdns.core.network.FilterPresetDto
import com.digitrob.digitdns.core.network.FilterProfileDto
import com.digitrob.digitdns.core.network.FilterProfileSaveRequest
import com.digitrob.digitdns.core.network.FilterProfileSaveResponse
import com.digitrob.digitdns.core.network.FilteringProfilesDto
import com.digitrob.digitdns.data.FilteringRepository
import io.mockk.coEvery
import io.mockk.coVerify
import io.mockk.mockk
import io.mockk.slot
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.test.StandardTestDispatcher
import kotlinx.coroutines.test.resetMain
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.test.setMain
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test

@OptIn(ExperimentalCoroutinesApi::class)
class FilteringRulesViewModelTest {

    private val dispatcher = StandardTestDispatcher()
    private lateinit var repository: FilteringRepository

    private val lists = listOf(
        FilterListDto(id = "custom", name = "Demo", enabled = true, domainCount = 2),
        FilterListDto(id = "preset-list", name = "HaGeZi", presetId = "hagezi-pro", enabled = false),
    )

    private val profile = FilterProfileDto(
        id = "fp_kids",
        name = "Kids",
        enabled = true,
        allowOnly = true,
        listIds = listOf("custom", "preset-list"),
        allowlist = listOf("school.example"),
        allowlistSources = listOf(
            AllowlistSourceDto(id = "al_1", name = "School", domains = listOf("a.example")),
            AllowlistSourceDto(id = "al_2", name = "Old", domains = listOf("b.example"), disabled = true),
        ),
    )

    @Before
    fun setUp() {
        Dispatchers.setMain(dispatcher)
        repository = mockk(relaxed = true)
    }

    @After
    fun tearDown() {
        Dispatchers.resetMain()
    }

    @Test
    fun editDraftCopiesProfileSelectionsAndCountsThem() = runTest(dispatcher) {
        coEvery { repository.profiles() } returns FilteringProfilesDto(
            profiles = listOf(profile),
            lists = lists,
            presets = listOf(FilterPresetDto(id = "hagezi-pro", name = "HaGeZi")),
        )
        val vm = FilteringRulesViewModel(repository)
        testScheduler.advanceUntilIdle()

        vm.openEdit(profile)
        val draft = vm.state.value.draft!!
        assertEquals("Kids", draft.name)
        assertTrue(draft.allowOnly)
        assertEquals(1, customListCount(draft, lists))
        assertEquals(1, presetListCount(draft, lists))
        assertEquals(2, allowlistCount(draft))
    }

    @Test
    fun saveSendsSelectionsAndClosesTheEditor() = runTest(dispatcher) {
        coEvery { repository.profiles() } returns FilteringProfilesDto(
            profiles = listOf(profile),
            lists = lists,
            presets = listOf(FilterPresetDto(id = "hagezi-pro", name = "HaGeZi")),
        )
        val saved = slot<FilterProfileSaveRequest>()
        coEvery { repository.saveProfile(capture(saved)) } returns FilterProfileSaveResponse(profile)

        val vm = FilteringRulesViewModel(repository)
        testScheduler.advanceUntilIdle()
        vm.openEdit(profile)
        vm.setName("Kids updated")
        vm.save()
        testScheduler.advanceUntilIdle()

        assertEquals("Kids updated", saved.captured.name)
        assertEquals(setOf("custom", "preset-list"), saved.captured.listIds.toSet())
        assertTrue(saved.captured.allowOnly)
        assertFalse(vm.state.value.editorOpen)
    }

    @Test
    fun uninstalledPresetBecomesAProfileOnlyPresetId() = runTest(dispatcher) {
        coEvery { repository.profiles() } returns FilteringProfilesDto(
            profiles = listOf(profile),
            lists = lists,
        )
        val vm = FilteringRulesViewModel(repository)
        testScheduler.advanceUntilIdle()
        vm.openEdit(profile)

        val preset = FilterPresetDto(id = "new-preset", name = "New preset")
        vm.togglePreset(preset, true)

        val draft = vm.state.value.draft!!
        assertTrue("new-preset" in draft.presetIds)
        assertEquals(2, presetListCount(draft, lists))
    }

    @Test
    fun allowOnlyStillCountsEnabledAllowlistsOnly() = runTest(dispatcher) {
        coEvery { repository.profiles() } returns FilteringProfilesDto(profiles = listOf(profile), lists = lists)
        val vm = FilteringRulesViewModel(repository)
        testScheduler.advanceUntilIdle()
        vm.openEdit(profile)

        assertEquals(2, allowlistCount(vm.state.value.draft!!))
        coVerify(exactly = 0) { repository.saveProfile(any()) }
    }
}

class FilteringRulesDraftUploadTest {
    private val dispatcher = StandardTestDispatcher()
    private lateinit var repository: FilteringRepository

    @Before
    fun setUp() {
        Dispatchers.setMain(dispatcher)
        repository = mockk(relaxed = true)
    }

    @After
    fun tearDown() {
        Dispatchers.resetMain()
    }

    @Test
    fun newProfileStagesUploadsAndAppliesThemOnSave() = runTest(dispatcher) {
        coEvery { repository.profiles() } returns FilteringProfilesDto(
            profiles = listOf(FilterProfileDto(id = "fp_new", name = "New")),
        )
        coEvery { repository.saveProfile(any()) } returns FilterProfileSaveResponse(
            profile = FilterProfileDto(id = "fp_new", name = "New"),
        )

        val vm = FilteringRulesViewModel(repository)
        testScheduler.advanceUntilIdle()
        vm.openNew()
        vm.setName("New")
        vm.addCustomList("School", "", "a.example\n")
        vm.importAllowlist("Allow", "b.example\n")

        val staged = vm.state.value.draft!!
        assertEquals(1, staged.pendingBlocklists.size)
        assertEquals(1, staged.pendingAllowlists.size)
        coVerify(exactly = 0) { repository.saveProfile(any()) }

        vm.save()
        testScheduler.advanceUntilIdle()

        coVerify(exactly = 1) { repository.saveProfile(any()) }
        coVerify(exactly = 1) {
            repository.addList("School", "", "", "a.example\n", "fp_new")
        }
        coVerify(exactly = 1) {
            repository.importAllowlist("fp_new", "Allow", "b.example\n", "")
        }
        assertFalse(vm.state.value.editorOpen)
    }

    @Test
    fun cancelDiscardsStagedUploadsWithoutNetworkWrites() = runTest(dispatcher) {
        coEvery { repository.profiles() } returns FilteringProfilesDto()
        val vm = FilteringRulesViewModel(repository)
        testScheduler.advanceUntilIdle()

        vm.openNew()
        vm.addCustomList("School", "", "a.example\n")
        vm.importAllowlist("Allow", "b.example\n")
        vm.closeEditor()
        testScheduler.advanceUntilIdle()

        coVerify(exactly = 0) { repository.saveProfile(any()) }
        coVerify(exactly = 0) { repository.addList(any(), any(), any(), any(), any()) }
        coVerify(exactly = 0) { repository.importAllowlist(any(), any(), any(), any()) }
    }
}
