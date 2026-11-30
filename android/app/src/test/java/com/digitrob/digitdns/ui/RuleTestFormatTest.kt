package com.digitrob.digitdns.ui

import com.digitrob.digitdns.core.network.RuleMatchDto
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

/** The wording that turns an ordered match list into an operator-readable decision. */
class RuleTestFormatTest {

    private fun customDirect() = RuleMatchDto(
        action = "DIRECT",
        rule = "Custom Direct",
        pattern = "ads.example",
        source = "custom",
        priority = 100,
    )

    private fun customBlock() = RuleMatchDto(
        action = "BLOCK",
        rule = "Custom Block",
        pattern = "*.example",
        source = "custom",
        priority = 80,
    )

    @Test
    fun summaryNamesTheWinnerAndEveryLaterMatchInOrder() {
        assertEquals(
            "Custom Direct wins; Custom Block also matched.",
            ruleMatchSummary(listOf(customDirect(), customBlock())),
        )
    }

    @Test
    fun summaryIsBlankForTheCommonSingleMatchCase() {
        assertEquals("", ruleMatchSummary(listOf(customDirect())))
    }

    @Test
    fun summaryIncludesAConflictWhenThereAreNoMatches() {
        assertEquals(
            "Rewrite ignored for a proxied name.",
            ruleMatchSummary(emptyList(), "Rewrite ignored for a proxied name"),
        )
    }

    @Test
    fun detailExplainsWildcardsAndSources() {
        val detail = ruleMatchDetail(customBlock())
        assertTrue(detail.contains("BLOCK"))
        assertTrue(detail.contains("Custom Block"))
        assertTrue(detail.contains("parent wildcard *.example"))
        assertTrue(detail.contains("source custom"))
    }
}
