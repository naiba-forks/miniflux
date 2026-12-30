// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// The regular digest records a comparison without blocking navigation or
// contacting the model. All other work is local to the briefing page.
function initializeBriefing() {
    const comparison = document.querySelector("[data-briefing-compare]");
    if (comparison) {
        sendPOSTRequest(comparison.href, { action: "compare" }).catch(() => {});
    }
    const root = document.querySelector("[data-briefing-url]");
    if (!root) return;

    const status = root.querySelector(".briefing-status");
    const finish = root.querySelector("[data-briefing-action=complete]");
    const mark = root.querySelector("[data-mark-briefing]");
    const confirmation = root.querySelector(".briefing-confirm");
    const read = root.querySelector("[data-briefing-action=read]");
    const cancel = root.querySelector("[data-briefing-action=cancel]");
    let pendingSaves = 0;
    let completing = false;

    function showConfirmation(show) {
        finish.parentElement.hidden = show;
        confirmation.hidden = !show;
        (show ? cancel : finish).focus();
    }

    confirmation?.addEventListener("keydown", event => {
        if (event.key === "Escape" && !completing) showConfirmation(false);
    });

    function updateControls() {
        if (!finish) return;
        finish.disabled = completing || pendingSaves > 0;
        read.disabled = finish.disabled;
        cancel.disabled = completing;
        if (mark) mark.disabled = completing;
    }

    // Keep keyboard actions from targeting a story hidden by a closed group.
    root.addEventListener("toggle", event => {
        if (event.target.matches("details:not([open])")) {
            event.target.querySelector(".current-item")?.classList.remove("current-item");
        }
    }, true);

    const highlightsOnly = root.querySelector("[data-topic-highlights]");
    const additionalStories = root.querySelectorAll(".briefing-additional");
    if (highlightsOnly && additionalStories.length) {
        highlightsOnly.closest("label").classList.remove("initially-hidden");
        highlightsOnly.addEventListener("change", () => {
            for (const group of additionalStories) {
                group.hidden = highlightsOnly.checked;
                if (group.hidden) group.querySelector(".current-item")?.classList.remove("current-item");
            }
        });
    }

    async function post(data) {
        const response = await sendPOSTRequest(root.dataset.briefingUrl, data);
        const used = root.querySelector("[data-briefing-used]");
        if (used && response.headers.has("X-Briefing-Requests")) {
            used.textContent = response.headers.get("X-Briefing-Requests");
        }
        if (!response.ok) {
            throw new Error(response.status === 429 ? root.dataset.limit : root.dataset.error);
        }
        return response.json();
    }

    const listen = root.querySelector("[data-read-briefing]");
    if (listen && window.speechSynthesis && window.SpeechSynthesisUtterance) {
        listen.hidden = false;
        const label = listen.textContent;
        let reading = null;
        function stop() {
            reading = null;
            window.speechSynthesis.cancel();
            listen.textContent = label;
        }
        listen.addEventListener("click", () => {
            if (reading) return stop();
            const points = root.querySelectorAll(".briefing-points [data-readable]");
            const highlights = points.length ? points : root.querySelectorAll(".briefing-highlight [data-readable]");
            const text = Array.from(highlights, item => item.textContent.trim()).join("\n");
            if (!text) return;
            const utterance = new SpeechSynthesisUtterance(text);
            utterance.lang = (document.body.dataset.userLanguage || "en_US").replace("_", "-");
            utterance.onend = utterance.onerror = () => {
                if (reading === utterance) {
                    reading = null;
                    listen.textContent = label;
                }
            };
            reading = utterance;
            listen.textContent = listen.dataset.labelStop;
            window.speechSynthesis.speak(utterance);
        });
        window.addEventListener("pagehide", stop);
    }

    async function summarize(button) {
        const ids = button.dataset.summarize.trim().split(" ").map(Number);
        const rows = ids.map(id => root.querySelector('[data-briefing-id="' + id + '"]'));
        const output = root.querySelector(".briefing-points");
        const progress = document.createElement("p");
        progress.textContent = root.dataset.generation;
        output.append(progress);
        try {
            const result = await post({ action: "summarize", entry_ids: ids });
            const points = document.createDocumentFragment();
            for (const point of result.points) {
                const paragraph = document.createElement("p");
                paragraph.dir = "auto";
                const finding = document.createElement("span");
                finding.dataset.readable = "";
                finding.textContent = point.text;
                paragraph.append(finding);
                for (const n of point.sources) {
                    const title = rows[n - 1].querySelector(".briefing-title");
                    const citation = title.cloneNode(false);
                    citation.className = "briefing-citation";
                    citation.textContent = "[" + n + "]";
                    citation.title = title.textContent;
                    citation.setAttribute("aria-label", title.textContent);
                    paragraph.append(" ", citation);
                }
                points.append(paragraph);
            }
            output.replaceChildren(points);
            button.hidden = true;
            if (result.cached) output.append(document.createTextNode(root.dataset.cached));
        } catch (error) {
            progress.textContent = error.message;
            setTimeout(() => progress.remove(), 6000);
        }
    }

    root.addEventListener("click", async event => {
        const button = event.target.closest("button[data-briefing-action],button[data-save-briefing],button[data-summarize]");
        if (!button || button.disabled || completing) return;
        status.textContent = "";
        const action = button.dataset.briefingAction;
        if (action === "cancel") return showConfirmation(false);
        // With only watches and saved articles, there is no ordinary
        // progress to record. The only action still requires confirmation.
        if (action === "complete" && (!mark || mark.checked)) return showConfirmation(true);
        if (action === "read" && (confirmation.hidden || (mark && !mark.checked))) return;
        button.disabled = true;
        const saving = button.hasAttribute("data-save-briefing");
        try {
            if (button.hasAttribute("data-summarize")) {
                await summarize(button);
            } else if (saving) {
                pendingSaves++;
                updateControls();
                const keep = button.getAttribute("aria-pressed") !== "true";
                await post({ action: keep ? "save" : "remove", entry_id: Number(button.dataset.saveBriefing) });
                button.setAttribute("aria-pressed", String(keep));
                button.querySelector(".icon-label").textContent = keep ? root.dataset.saved : root.dataset.save;
            } else {
                if (action === "minutes") {
                    await post({ action, minutes: Number(root.dataset.minutes) });
                    button.hidden = true;
                    status.textContent = button.dataset.success;
                    return;
                }
                completing = true;
                updateControls();
                await post({ action, round_id: Number(button.dataset.undo || root.dataset.round) });
                // Loading a fresh snapshot also resets the optional read checkbox.
                location.replace(root.dataset.briefingUrl + "?minutes=" + root.dataset.minutes);
            }
        } catch (error) {
            completing = false;
            status.textContent = root.dataset.error;
            showToastNotification("read", root.dataset.error);
        } finally {
            if (saving) pendingSaves--;
            button.disabled = false;
            updateControls();
        }
    });
}
initializeBriefing();
