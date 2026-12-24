"use strict";

// --- DOM references ---

var sourcePane = document.getElementById("source-pane");
var refsPane = document.getElementById("refs-pane");
var refsTitle = document.getElementById("refs-title");
var refsBody = document.getElementById("refs-body");
var activeGroupId = null;
var openerIdent = null;

// --- Refs panel ---

function showRefsPanel() {
	refsPane.inert = false;
	refsPane.classList.add("open");
}

function openRefsPanel(gid) {
	activeGroupId = gid;
	highlightGroup(gid);
	refsBody.textContent = "";
	refsTitle.textContent = "Loading references...";
	showRefsPanel();
	fetch("/group?id=" + encodeURIComponent(gid) + "&generation=" + document.body.dataset.generation)
		.then(function (r) {
			if (r.status === 409) throw new Error("Index changed. Reload the page to see current references.");
			if (!r.ok) throw new Error("/group: " + r.status + " " + r.statusText);
			return r.json();
		})
		.then(function (data) {
			if (activeGroupId !== gid) return;
			data.files = data.files || [];
			renderRefs(data);
		})
		.catch(function (err) {
			if (activeGroupId !== gid) return;
			refsTitle.textContent = String(err);
			while (refsBody.firstChild) refsBody.removeChild(refsBody.firstChild);
		});
}

function closeRefsPanel() {
	activeGroupId = null;
	clearHighlights();
	refsPane.inert = true;
	refsPane.classList.remove("open");
	if (openerIdent) openerIdent.focus();
	openerIdent = null;
}

// --- Source highlighting ---

function highlightGroup(gid) {
	clearHighlights();
	var els = document.querySelectorAll('.ident[data-group="' + gid + '"], .ident[data-qualified="' + gid + '"]');
	for (var i = 0; i < els.length; i++) {
		els[i].classList.add("highlight");
	}
}

function clearHighlights() {
	var els = document.querySelectorAll(".ident.highlight");
	for (var i = 0; i < els.length; i++) {
		els[i].classList.remove("highlight");
	}
}

// --- Event handlers ---

document.getElementById("refs-close").addEventListener("click", closeRefsPanel);

function onIdentActivate(e) {
	var el = e.target;
	while (el && !el.classList.contains("ident")) {
		if (el === sourcePane) return;
		el = el.parentElement;
	}
	if (!el) return;

	var gid = el.getAttribute("data-group");
	if (!gid) return;
	if (gid === activeGroupId) {
		closeRefsPanel();
	} else {
		openerIdent = el;
		openRefsPanel(gid);
		if (e.type === "keydown") document.getElementById("refs-close").focus();
	}
}

sourcePane.addEventListener("click", onIdentActivate);
sourcePane.addEventListener("keydown", function (e) {
	if (
		(e.key === "Enter" || e.key === " ") &&
		e.target.classList.contains("ident")
	) {
		e.preventDefault();
		onIdentActivate(e);
	}
});

// --- Refs rendering ---
//
// The /group?id=N endpoint returns JSON with the following structure:
//
//   {
//     name: string,          // identifier name
//     kind: string,          // "type", "func", "method", "field", "var", "const", "package", "label"
//     pkg:  string,          // package path where defined
//     files: [{
//       file: string,        // relative file path
//       pkg:  string,        // package path the file belongs to
//       snippets: [{
//         context_start: int, // 1-based line number of first context line
//         context: [string], // source lines surrounding the references
//         highlights: [{
//           line: int,       // 1-based line number
//           col:  int,       // 1-based column in UTF-16 code units
//           len:  int,       // identifier length in UTF-16 code units
//           kind: string     // "def" or "use"
//         }]
//       }]
//     }]
//   }

function renderRefs(data) {
	refsTitle.textContent = formatRefsTitle(data);
	while (refsBody.firstChild) refsBody.removeChild(refsBody.firstChild);
	for (var i = 0; i < data.files.length; i++) {
		refsBody.appendChild(renderFileGroup(data.files[i]));
	}
}

function formatRefsTitle(data) {
	var defs = 0,
		uses = 0;
	for (var fi = 0; fi < data.files.length; fi++) {
		var snippets = data.files[fi].snippets;
		for (var si = 0; si < snippets.length; si++) {
			var hls = snippets[si].highlights;
			for (var hi = 0; hi < hls.length; hi++) {
				if (hls[hi].kind === "def") defs++;
				else uses++;
			}
		}
	}
	return (
		data.kind +
		" " +
		data.name +
		" (" +
		data.pkg +
		") \u2014 " +
		defs +
		" def(s), " +
		uses +
		" use(s)"
	);
}

function renderFileGroup(file) {
	var div = document.createElement("div");
	div.className = "ref-group";

	var header = document.createElement("div");
	header.className = "ref-file-header";
	var link = document.createElement("a");
	link.href = "/file?path=" + encodeURIComponent(file.file);
	link.textContent = file.file;
	header.appendChild(link);
	if (file.pkg) {
		var pkgSpan = document.createElement("span");
		pkgSpan.className = "ref-file-pkg";
		pkgSpan.textContent = file.pkg;
		header.appendChild(pkgSpan);
	}
	div.appendChild(header);

	for (var i = 0; i < file.snippets.length; i++) {
		div.appendChild(renderSnippet(file.snippets[i]));
	}
	return div;
}

function renderSnippet(snippet) {
	var div = document.createElement("div");
	div.className = "ref-snippet";

	// Index highlights by line number.
	var hlByLine = {};
	for (var i = 0; i < snippet.highlights.length; i++) {
		var h = snippet.highlights[i];
		if (!hlByLine[h.line]) hlByLine[h.line] = [];
		hlByLine[h.line].push(h);
	}

	for (var i = 0; i < snippet.context.length; i++) {
		var lineNum = snippet.context_start + i;
		var lineText = snippet.context[i];
		div.appendChild(renderLine(lineNum, lineText, hlByLine[lineNum]));
	}
	return div;
}

function renderLine(lineNum, text, highlights) {
	var div = document.createElement("div");
	div.className = "ref-line";

	var numSpan = document.createElement("span");
	numSpan.className = "ref-line-num";
	numSpan.textContent = String(lineNum);
	div.appendChild(numSpan);

	var content = document.createElement("span");
	content.className = "ref-line-content";
	if (highlights) {
		renderHighlightedText(content, text, highlights);
	} else {
		content.textContent = text;
	}
	div.appendChild(content);

	return div;
}

function renderHighlightedText(container, text, highlights) {
	highlights.sort(function (a, b) {
		return a.col - b.col;
	});
	var cursor = 0;
	for (var i = 0; i < highlights.length; i++) {
		var start = highlights[i].col - 1;
		var end = start + highlights[i].len;
		if (start > cursor) {
			container.appendChild(
				document.createTextNode(text.substring(cursor, start)),
			);
		}
		var span = document.createElement("span");
		span.className = "ref-ident " + highlights[i].kind;
		span.textContent = text.substring(start, end);
		container.appendChild(span);
		cursor = end;
	}
	if (cursor < text.length) {
		container.appendChild(document.createTextNode(text.substring(cursor)));
	}
}
