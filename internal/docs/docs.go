package docs

import (
	_ "embed"
	"net/http"

	"github.com/gin-gonic/gin"
)

//go:embed openapi.json
var OpenAPISpec []byte

const docsHTML = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>Tomato Live API Documentation</title>
  <style>
    :root {
      color-scheme: light dark;
      --bg: #f8fafc;
      --card: #ffffff;
      --text: #0f172a;
      --muted: #475569;
      --border: #e2e8f0;
      --get: #0369a1;
      --get-bg: #e0f2fe;
      --post: #15803d;
      --post-bg: #dcfce7;
      --code-bg: #f1f5f9;
    }
    @media (prefers-color-scheme: dark) {
      :root {
        --bg: #0f172a;
        --card: #1e293b;
        --text: #f1f5f9;
        --muted: #94a3b8;
        --border: #334155;
        --get: #7dd3fc;
        --get-bg: #0c4a6e;
        --post: #86efac;
        --post-bg: #14532d;
        --code-bg: #0f172a;
      }
    }
    * { box-sizing: border-box; }
    body {
      margin: 0;
      font-family: ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
      background: var(--bg);
      color: var(--text);
      line-height: 1.5;
    }
    header {
      padding: 1.5rem 2rem;
      border-bottom: 1px solid var(--border);
      background: var(--card);
    }
    header h1 { margin: 0 0 0.35rem 0; font-size: 1.5rem; }
    header p { margin: 0; color: var(--muted); max-width: 72ch; }
    main { max-width: 960px; margin: 1.5rem auto; padding: 0 1.25rem 3rem; }
    .endpoint {
      background: var(--card);
      border: 1px solid var(--border);
      border-radius: 10px;
      margin-bottom: 1rem;
      overflow: hidden;
    }
    .ep-head {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 0.85rem 1rem;
      cursor: pointer;
      user-select: none;
    }
    .method {
      font-size: 0.75rem;
      font-weight: 700;
      letter-spacing: 0.04em;
      padding: 0.2rem 0.55rem;
      border-radius: 6px;
      text-transform: uppercase;
      min-width: 52px;
      text-align: center;
    }
    .method.GET { color: var(--get); background: var(--get-bg); }
    .method.POST { color: var(--post); background: var(--post-bg); }
    .path { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-weight: 600; font-size: 0.95rem; }
    .summary { color: var(--muted); font-size: 0.9rem; margin-left: auto; }
    .ep-body { border-top: 1px solid var(--border); padding: 1rem; font-size: 0.92rem; }
    .meta { color: var(--muted); margin: 0 0 0.75rem 0; }
    h3 { font-size: 0.85rem; text-transform: uppercase; letter-spacing: 0.05em; color: var(--muted); margin: 0.9rem 0 0.35rem; }
    pre {
      margin: 0.25rem 0 0;
      padding: 0.75rem;
      background: var(--code-bg);
      border: 1px solid var(--border);
      border-radius: 6px;
      overflow-x: auto;
      font-size: 0.8rem;
    }
    table { width: 100%; border-collapse: collapse; font-size: 0.88rem; }
    th, td { text-align: left; padding: 0.4rem 0.5rem; border-bottom: 1px solid var(--border); vertical-align: top; }
    a { color: var(--get); }
    .pill { font-size: 0.75rem; padding: 0.1rem 0.4rem; border: 1px solid var(--border); border-radius: 999px; color: var(--muted); }
  </style>
</head>
<body>
  <header>
    <h1 id="title">Tomato Live API</h1>
    <p id="desc">Loading OpenAPI 3.0.3 specification...</p>
    <p style="margin-top:0.5rem;font-size:0.85rem;">Raw OpenAPI JSON: <a href="/openapi.json">/openapi.json</a></p>
  </header>
  <main id="content"></main>
  <script>
    (async function () {
      const container = document.getElementById("content");
      try {
        const res = await fetch("/openapi.json");
        const spec = await res.json();
        document.getElementById("title").textContent = spec.info.title + " v" + spec.info.version;
        document.getElementById("desc").textContent = spec.info.description || "";

        function resolveSchema(s, depth) {
          if (!s || depth > 5) return s || {};
          if (s.$ref) {
            const name = s.$ref.split("/").pop();
            return resolveSchema((spec.components && spec.components.schemas && spec.components.schemas[name]) || {}, depth + 1);
          }
          if (s.allOf) {
            return Object.assign({}, ...s.allOf.map((x) => resolveSchema(x, depth + 1)));
          }
          if (s.properties) {
            const out = { type: s.type || "object", properties: {} };
            if (s.required) out.required = s.required;
            for (const [k, v] of Object.entries(s.properties)) {
              out.properties[k] = resolveSchema(v, depth + 1);
            }
            return out;
          }
          if (s.items) {
            return Object.assign({}, s, { items: resolveSchema(s.items, depth + 1) });
          }
          return s;
        }

        function esc(str) {
          return String(str).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
        }

        for (const [path, methods] of Object.entries(spec.paths || {})) {
          for (const [method, op] of Object.entries(methods)) {
            const m = method.toUpperCase();
            const card = document.createElement("details");
            card.className = "endpoint";
            card.open = false;

            const auth = op.security && op.security.length ? '<span class="pill">Bearer JWT</span>' : '';
            const paramsHTML = (op.parameters && op.parameters.length)
              ? '<h3>Parameters</h3><table><tr><th>Name</th><th>In</th><th>Required</th><th>Description</th></tr>' +
                op.parameters.map((p) =>
                  '<tr><td><code>' + esc(p.name) + '</code></td><td>' + esc(p.in) + '</td><td>' + (p.required ? 'yes' : 'no') + '</td><td>' + esc(p.description || '') + '</td></tr>'
                ).join('') + '</table>'
              : '';

            let reqHTML = '';
            if (op.requestBody && op.requestBody.content && op.requestBody.content["application/json"]) {
              const schema = resolveSchema(op.requestBody.content["application/json"].schema, 0);
              reqHTML = '<h3>Request Body (application/json)</h3><pre>' + esc(JSON.stringify(schema, null, 2)) + '</pre>';
            }

            const respRows = Object.entries(op.responses || {}).map(([code, r]) => {
              const ct = r.content ? Object.keys(r.content)[0] : '';
              return '<tr><td><code>' + esc(code) + '</code></td><td>' + esc(ct) + '</td><td>' + esc(r.description || '') + '</td></tr>';
            }).join('');

            card.innerHTML =
              '<summary class="ep-head">' +
              '<span class="method ' + m + '">' + m + '</span>' +
              '<span class="path">' + esc(path) + '</span>' +
              auth +
              '<span class="summary">' + esc(op.summary || '') + '</span>' +
              '</summary>' +
              '<div class="ep-body">' +
              (op.description ? '<p class="meta">' + esc(op.description) + '</p>' : '') +
              paramsHTML +
              reqHTML +
              '<h3>Responses</h3><table><tr><th>Status</th><th>Content</th><th>Description</th></tr>' + respRows + '</table>' +
              '</div>';
            container.appendChild(card);
          }
        }
      } catch (err) {
        container.textContent = "Failed to load /openapi.json: " + err;
      }
    })();
  </script>
</body>
</html>
`

func SpecHandler(c *gin.Context) {
	c.Data(http.StatusOK, "application/json; charset=utf-8", OpenAPISpec)
}

func UIHandler(c *gin.Context) {
	c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(docsHTML))
}
