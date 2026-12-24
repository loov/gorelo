"use strict";

// Theme toggle: cycles system -> light -> dark -> system.
// Persists choice in localStorage; other tabs follow via the storage event.

var STORAGE_KEY = "mast-browser-theme";
var THEMES = ["system", "light", "dark"];
var LABELS = { system: "auto", light: "light", dark: "dark" };

function validTheme(theme) {
	return THEMES.indexOf(theme) >= 0 ? theme : "system";
}

var selectedTheme = "system";
try {
	selectedTheme = validTheme(localStorage.getItem(STORAGE_KEY));
} catch {
	// Storage can be disabled for the page.
}

// Source navigation creates a new document. Copy the current choice on
// every load, including when localStorage is unavailable.
var sourceFrame = document.querySelector('iframe[name="src"]');
function syncSourceTheme() {
	if (sourceFrame && sourceFrame.contentDocument) {
		var child = sourceFrame.contentWindow;
		if (child && typeof child.applyTheme === "function") child.applyTheme(selectedTheme);
	}
}
if (sourceFrame) sourceFrame.addEventListener("load", syncSourceTheme);

function applyTheme(theme) {
	selectedTheme = theme;
	syncSourceTheme();
	var root = document.documentElement;
	root.removeAttribute("data-theme");
	if (theme === "light" || theme === "dark") {
		root.setAttribute("data-theme", theme);
	}
	var btn = document.getElementById("theme-toggle");
	if (btn) {
		btn.textContent = "[" + LABELS[theme] + "]";
		btn.title = "Theme: " + theme + " (click to cycle)";
	}
}

function cycleTheme() {
	var next = THEMES[(THEMES.indexOf(selectedTheme) + 1) % THEMES.length];
	applyTheme(next);
	try {
		localStorage.setItem(STORAGE_KEY, next);
	} catch {
		// Keep the choice for this page even if it cannot be saved.
	}
}

// Apply on load.
applyTheme(selectedTheme);

// Listen for storage changes from other frames.
window.addEventListener("storage", function (e) {
	if (e.key === STORAGE_KEY) {
		applyTheme(validTheme(e.newValue));
	}
});

// Bind toggle button.
var toggleBtn = document.getElementById("theme-toggle");
if (toggleBtn) {
	toggleBtn.addEventListener("click", cycleTheme);
}
