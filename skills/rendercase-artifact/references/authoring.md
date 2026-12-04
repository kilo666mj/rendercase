# Authoring visual artifacts

Use the smallest visual form that makes the relationship clear:

- Mermaid flowchart for architecture, ownership, branching, and data flow.
- Mermaid sequence diagram for interactions across time.
- A semantic table for exact responsibility or option comparisons.
- Ordered cards or a timeline for migration plans.

## Diagrams

For Mermaid, bundle a pinned `mermaid.min.js` inside the artifact; the content
frame blocks every network request, so a CDN script never loads. Use a theme
matching the page. Put the Mermaid source in a `pre.mermaid` element.
Accompany each diagram with a concise prose explanation or responsibility
table; do not make meaning depend only on color or arrow style.

One bad label makes Mermaid replace the whole diagram with a "Syntax error in
text" graphic. Render each diagram on its own and restore its source when it
fails, so a mistake costs one readable code block instead:

```html
<script src="mermaid.min.js"></script>
<script type="module">
  mermaid.initialize({ startOnLoad: false, suppressErrorRendering: true });
  for (const el of document.querySelectorAll('pre.mermaid')) {
    const source = el.textContent;
    try { await mermaid.run({ nodes: [el] }); } catch { el.textContent = source; }
  }
</script>
```

Most syntax errors come from label text. Follow these rules:

- Quote every flowchart node and edge label that has anything beyond letters,
  digits and spaces: `B["prod_sql (REST)"]`, `A -->|"GET /api/query"| B`.
  Unquoted `( ) { } [ ] / "` break the parser.
- Inside a quoted label write `#quot;` for a double quote.
- Never use `end` as a node ID.
- In sequence diagram messages write `#59;` for a semicolon.
- Escape `<`, `>` and `&` as HTML entities in the `pre`, except `<br/>` for a
  line break in a label.

Open the page in a browser before publishing and confirm every diagram drew.

Keep node labels short. Put rationale and caveats outside the diagram. Prefer
left-to-right flows for pipelines and top-to-bottom flows for hierarchies.
Distinguish current and proposed components explicitly rather than blending
them into one unlabeled diagram.

## Layout

- Start with the outcome or proposed boundary.
- Follow with the visual architecture, then responsibility table, migration
  sequence, risks, and open decisions when relevant.
- Use `minmax(0, 1fr)` for responsive grid tracks and `min-width: 0` for grid
  and flex children.
- Wrap long identifiers and constrain wide tables in an overflow container.
- Avoid tiny diagram text and fixed-width desktop-only canvases.
- Keep printing usable with a simple `@media print` rule.
- Artifacts run in a sandboxed frame, so plain links to other artifacts do
  nothing. Link with `parent.postMessage({rc:1,type:'open',artifact:'a_…'},'*')`
  on click (README: Links between artifacts). External links can't be opened.

## Design-system selection

Inspect the represented project's existing CSS, templates, theme tokens, or
brand assets first. Reuse only assets safe to include. When the user or project
does not provide a design system, call `rendercase_get_branding` and map its
active colors to CSS custom properties. Its `logo_url`, when present, may be
downloaded into the bundle and used as the Rendercase identity; do not hotlink
it or imply that it belongs to the represented project. User and project styling
takes precedence. Use system fonts, strong hierarchy, and minimal animation.
Remote libraries are acceptable when needed, but local or inline assets make
the artifact more durable.
