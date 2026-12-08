package com.digitrob.digitdns.data

import com.digitrob.digitdns.core.security.SecretStore
import com.digitrob.digitdns.domain.model.SubscriberLink
import io.mockk.every
import io.mockk.mockk
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test

class SubscriberSessionTest {

    private val store = mockk<SecretStore>(relaxed = true)

    @Before
    fun setUp() {
        every { store.migrateLegacySubscriberIfNeeded() } returns null
        every { store.subscriberProfileIDs() } returns emptyList()
        every { store.activeSubscriberID() } returns null
    }

    private fun link(host: String, token: String) =
        SubscriberLink.parse("https://$host/sub/$token")!!

    @Test
    fun adoptingTwoLinksKeepsBothAndSwitchesTheActiveOne() {
        val session = SubscriberSession(store)
        val norwich = link("norwich.example", "abcdef1234567890")
        val minsk = link("minsk.example", "1234567890abcdef")

        session.adopt(norwich, "secret-a", save = true)
        session.adopt(minsk, "secret-b", save = true)

        assertEquals(2, session.profiles.value.size)
        assertEquals(minsk.portalUrl, session.currentLink()?.portalUrl)
        assertEquals("secret-b", session.secret())
    }

    @Test
    fun reAdoptingTheSamePortalUpdatesInsteadOfDuplicating() {
        val session = SubscriberSession(store)
        val norwich = link("norwich.example", "abcdef1234567890")

        session.adopt(norwich, "first", save = true)
        session.adopt(norwich, "second", save = true)

        assertEquals(1, session.profiles.value.size)
        assertEquals("second", session.secret())
    }

    @Test
    fun switchingAndRemovingOneLeavesTheOther() {
        val session = SubscriberSession(store)
        val norwich = link("norwich.example", "abcdef1234567890")
        val minsk = link("minsk.example", "1234567890abcdef")
        session.adopt(norwich, "a", save = true)
        val norwichId = session.profiles.value.single().id
        session.adopt(minsk, "b", save = true)

        assertTrue(session.switchTo(norwichId))
        assertEquals(norwich.portalUrl, session.currentLink()?.portalUrl)

        session.remove(norwichId)
        assertEquals(1, session.profiles.value.size)
        assertEquals(minsk.portalUrl, session.currentLink()?.portalUrl)
    }

    @Test
    fun removingTheLastProfileClearsTheActiveLink() {
        val session = SubscriberSession(store)
        val norwich = link("norwich.example", "abcdef1234567890")
        session.adopt(norwich, "a", save = true)

        session.remove(session.profiles.value.single().id)

        assertTrue(session.profiles.value.isEmpty())
        assertNull(session.currentLink())
    }

    @Test
    fun aLegacySingleSubscriptionBecomesTheFirstProfile() {
        every { store.migrateLegacySubscriberIfNeeded() } returns "legacy-id"
        every { store.subscriberProfileIDs() } returns listOf("legacy-id")
        every { store.subscriberLink("legacy-id") } returns
            "https://legacy.example/sub/abcdef1234567890"
        every { store.subscriberSecret("legacy-id") } returns "legacy-secret"
        every { store.subscriberLabel("legacy-id") } returns "Legacy account"
        every { store.activeSubscriberID() } returns "legacy-id"

        val session = SubscriberSession(store)

        assertEquals(1, session.profiles.value.size)
        assertEquals("Legacy account", session.currentLabel())
        assertEquals("legacy-secret", session.secret())
        assertEquals(
            "https://legacy.example/sub/abcdef1234567890",
            session.currentLink()?.portalUrl,
        )
    }
}
