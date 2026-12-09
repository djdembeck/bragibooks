---
name: Bragi Books
description: The Record workspace — a neutral white-and-gold work surface for batch audiobook operations.
colors:
  bg: "#f5f5f4"
  panel: "#ffffff"
  surface: "#f8f8f6"
  surface-hover: "#efefec"
  surface-pressed: "#e7e7e2"
  elevated: "#eeeee9"
  border: "#d7d7d0"
  border-subtle: "#e3e3dc"
  border-strong: "#92928a"
  text: "#292923"
  text-secondary: "#4c4c43"
  text-muted: "#65655a"
  text-placeholder: "#727267"
  brand-gold: "#ffe08a"
  gold-hover: "#ffda70"
  gold-pressed: "#f4cd62"
  gold-ink: "#302609"
  gold-wash: "#fff4d3"
  action: "#705413"
  provenance: "#8a286d"
  provenance-bg: "#f8edf5"
  provenance-border: "#dcc2d5"
  state-red: "#b3261e"
  state-red-bg: "#fdecea"
  state-red-border: "#e7b9b5"
  state-amber: "#80530b"
  state-amber-bg: "#fff4d6"
  state-amber-border: "#dfc58d"
  state-green: "#286442"
  state-green-bg: "#eaf3eb"
  state-green-border: "#b6d0bc"
  state-blue: "#4c5155"
  state-blue-bg: "#f0f1ef"
  state-blue-border: "#c9cdc6"
typography:
  display:
    fontFamily: "Public Sans, ui-sans-serif, system-ui, -apple-system, 'Segoe UI', Roboto, sans-serif"
    fontSize: "clamp(1.5rem, 1.35rem + 0.6vw, 2rem)"
    fontWeight: 700
    lineHeight: 1.25
    letterSpacing: "-0.02em"
  title:
    fontFamily: "Public Sans, ui-sans-serif, system-ui, -apple-system, 'Segoe UI', Roboto, sans-serif"
    fontSize: "1.25rem"
    fontWeight: 700
    letterSpacing: "-0.025em"
  body:
    fontFamily: "ui-sans-serif, system-ui, -apple-system, 'Segoe UI', Roboto, 'Helvetica Neue', Arial, sans-serif"
    fontSize: "16px"
    fontWeight: 400
    lineHeight: 1.5
  label:
    fontWeight: 600
    fontSize: "14px"
  badge:
    fontWeight: 600
    fontSize: "11px"
    letterSpacing: "0.05em"
    textTransform: "uppercase"
  monospace:
    fontFamily: "ui-monospace, 'Cascadia Code', 'JetBrains Mono', 'Fira Code', 'SF Mono', 'Consolas', monospace"
rounded:
  sm: "0.375rem"
  md: "0.625rem"
  lg: "0.75rem"
spacing:
  content-max: "90rem"
  content-padding: "2rem 2.5rem 3rem"
  card-padding: "1rem"
  button-padding: "0.5rem 1rem"
  input-padding: "0.5rem 0.75rem"
  nav-min-height: "4.25rem"
components:
  button-primary:
    backgroundColor: "{colors.brand-gold}"
    textColor: "{colors.gold-ink}"
    rounded: "{rounded.sm}"
    padding: "{spacing.button-padding}"
  button-primary-hover:
    backgroundColor: "{colors.gold-hover}"
  button-primary-active:
    backgroundColor: "{colors.gold-pressed}"
  button-secondary:
    backgroundColor: "{colors.surface}"
    textColor: "{colors.text}"
    rounded: "{rounded.sm}"
    padding: "{spacing.button-padding}"
  button-secondary-hover:
    backgroundColor: "{colors.surface-hover}"
  button-ghost:
    backgroundColor: "transparent"
    textColor: "{colors.text-secondary}"
    rounded: "{rounded.sm}"
    padding: "{spacing.button-padding}"
  button-ghost-hover:
    backgroundColor: "{colors.surface-hover}"
    textColor: "{colors.text}"
  button-danger:
    backgroundColor: "{colors.state-red-bg}"
    textColor: "{colors.state-red}"
    rounded: "{rounded.sm}"
    padding: "{spacing.button-padding}"
  input-field:
    backgroundColor: "{colors.surface}"
    textColor: "{colors.text}"
    rounded: "{rounded.sm}"
    padding: "{spacing.input-padding}"
  badge-status:
    backgroundColor: "{colors.surface}"
    textColor: "{colors.text-secondary}"
    rounded: "{rounded.sm}"
    padding: "0.125rem 0.5rem"
  activity-label:
    textColor: "{colors.text-secondary}"
    fontSize: "12px"
    fontWeight: 600
  card-panel:
    backgroundColor: "{colors.panel}"
    rounded: "{rounded.md}"
    padding: "{spacing.card-padding}"
---

# Design System: Bragi Books

## Overview

**Creative North Star: "The Record Workspace"**

Bragi Books is a work surface for its operator. Neutral white and graphite panels carry the work — import lists, match rows, the queue, the finished library — while the original develop gold is the chrome and the action: the sticky top bar, the primary buttons, the pale selection wash. The app runs in Operate mode: a batch of sources is reviewed at a glance, exceptions go to a focused record inspector, and the included books are approved in one counted save. Density comes from honest rows, hairline borders, and state that reads at 16px — not from ornament.

The earlier dark tape-editor world (Merge Bench, station rail, splice meters) is retired and replaced by this neutral/gold app-wide rollout. What did not change is the brand: the exact original stacked-books mark and favicon restored from develop, Public Sans 700 headings, and the unchanged system body face.

**Key Characteristics:**
- Neutral white/graphite work surfaces; gold reserved for the header, primary actions, and selection wash
- The same workspace at night: warm graphite surfaces and a dimmed gold header, with gold still carrying action and selection
- Pale-gold selection (#fff4d3); dark gold/graphite (#705413) for secondary actions and focus, not blue
- Public Sans 700 (self-hosted, OFL-licensed) headings; system sans body; mono for paths, IDs, output
- Flat panels: 4–12px radii by role, 1px hairlines; shadows reserved for their roles (button seat, picker, modal)
- Honest state: absent values labeled plainly; StatusBadge is glyph + word + color; reduced motion collapses all animation
- Original develop branding: stacked-books logo and favicon, unmodified

## Colors

Neutral stone ground with one gold accent and a four-state guard.

### Primary
- **Brand Gold** (`#ffe08a`): the top bar, primary buttons, the skip link — always paired with dark gold ink (`#302609`). Hover `#ffda70`, pressed `#f4cd62`.
- **Pale Gold Wash** (`#fff4d3`, `--workspace-selected`): selection — selected rows and lists, the pressed mode segment, text/in-field selection.

### Secondary
- **Dark Gold** (`#705413`, `--workspace-action` / `--focus-ring`): inline links, checked boxes and radio dots, the primary button's border (hover `#806115`), and the 3px keyboard focus outline. The pinned replacement for blue/cobalt on secondary and focus.
- **Graphite Ink Range** (`#292923` → `#4c4c43` → `#65655a`): headings, body, muted copy.
- **Button Boundary** (`#92701c`): the 1.5px border that seats the gold button on light surfaces.

### Tertiary
- **Provenance Magenta** (`#8a286d`; wash `#f8edf5`, border `#dcc2d5`): the AudiobookDB-sourced data mark. The only magenta.

### Neutral
- **Ground** `#f5f5f4`: page background.
- **Panel** `#ffffff`: cards, panels, lists, dialogs.
- **Surface** `#f8f8f6`: inputs, toolbars, striped header rows.
- **Surface Hover / Pressed** `#efefec` / `#e7e7e2`: row and control hover, pressed states.
- **Elevated** `#eeeee9`: skeleton fills.
- **Lines**: `#d7d7d0` hairline, `#e3e3dc` divider, `#92928a` strong border and input stroke.
- **State guards**: red `#b3261e` / `#fdecea` / `#e7b9b5`; amber `#80530b` / `#fff4d6` / `#dfc58d`; green `#286442` / `#eaf3eb` / `#b6d0bc`; inform blue-grey `#4c5155` / `#f0f1ef` / `#c9cdc6` (declared, sparse).

### Named Rules
**The Gold-Where-Hands-Go Rule.** Gold (`#ffe08a`) marks where a hand goes: the top bar, primary buttons, and the pale selection wash. It is never heading ink, never status, never decoration.

**The Provenance-Magenta Rule.** Magenta (`#8a286d`) marks data sourced from AudiobookDB and always ships with the "AbDB" word mark. Never status, never action, never ornament.

**The Dark-Gold Focus Rule.** Keyboard focus and secondary actions draw from the dark gold/graphite family (`#705413`). Blue and cobalt are not focus or selection colors in this system.

### Dark appearance

Dark re-points the same token names; it is not a second component system. Every route inherits it because route CSS reads the shared tokens. The resolved theme is carried on `<html data-theme="dark">`, and `color-scheme: dark` hands native controls and menus the same answer.

| Role | Light | Dark |
|---|---|---|
| Page ground | `#f5f5f4` | `#171713` |
| Panel | `#ffffff` | `#1f1f1a` |
| Surface / hover / pressed | `#f8f8f6` / `#efefec` / `#e7e7e2` | `#24241e` / `#2b2b24` / `#34342c` |
| Skeleton fill | `#eeeee9` | `#2e2e27` |
| Hairline / subtle / strong | `#d7d7d0` / `#e3e3dc` / `#92928a` | `#45453a` / `#35352c` / `#77776a` |
| Ink / secondary / muted / placeholder | `#292923` / `#4c4c43` / `#65655a` / `#727267` | `#ecece3` / `#c9c9bd` / `#a5a597` / `#929286` |
| Header | `#ffe08a` | `#d9b85e` |
| Header link / hover / active | `#302609` / `#f3cf73` / `#ffffff` | `#302609` / `#c9a84a` / `#fff8e6` |
| Action and focus | `#705413` | `#e8c873` / focus `#f2c96d` |
| Selection wash | `#fff4d3` | `#4a3d18` |
| Gold wash ink | `#302609` | `#ffe6a3` |
| Provenance | `#8a286d` on `#f8edf5` | `#f0a6d6` on `#34212d` |
| State red | `#b3261e` on `#fdecea` | `#f2938c` on `#3a1e1c` |
| State amber | `#80530b` on `#fff4d6` | `#f0c879` on `#352913` |
| State green | `#286442` on `#eaf3eb` | `#9bd5ae` on `#1b2d21` |
| State blue-grey | `#4c5155` on `#f0f1ef` | `#c6cbc4` on `#262a25` |

At night the header keeps the brand's gold at lower luminance: `#d9b85e` with dark `#302609` links, a `#c9a84a` hover, and a cream `#fff8e6` active chip. The original black stacked-books mark stays black. Header focus uses `#302609` because the page focus ring `#f2c96d` disappears on gold. Primary buttons keep the exact brand-gold fill and `#302609` ink; the checked control face becomes brass with dark ink, and the checked radio keeps a dark face with a brass ring and dot.

The state washes are dark surfaces with light ink, never a tinted light panel. Every wash keeps its word and glyph, so the color remains a second signal. Selected rows lift muted metadata to secondary ink (`#c9c9bd`); the muted `#a5a597` measures 4.27:1 on the amber wash and is not reused there.

## Typography

**Display Font:** Public Sans 700 — Latin subset, self-hosted at `/fonts/public-sans-latin-700.woff2`, SIL OFL 1.1 (license travels at `/fonts/PublicSans-LICENSE.txt`; no hosted CSS or font requests at runtime).
**Body Font:** system sans (`ui-sans-serif, system-ui, -apple-system, 'Segoe UI', Roboto, …`).
**Technical Font:** system mono (`ui-monospace, 'Cascadia Code', 'JetBrains Mono', …`) for paths, job IDs, and output.

**Character:** a confident, slightly tight humanist voice for headings and the wordmark over a quiet system face for the row work; mono whenever a value is a path, ID, or machine output.

### Hierarchy
- **Display** (700, `clamp(1.5rem, 1.35rem + 0.6vw, 2rem)`, 1.25, −0.02em): page titles under the page-header rule. Public Sans scopes to h1–h3 app-wide, so record titles (h3) and other section headings carry it too.
- **Title** (700–650, 1.0625–1.25rem): wordmark (20px 700, −0.025em) and section headings (17px 650).
- **Body** (400, 16px, 1.5): prose kept to 65ch; dense rows step down 14 → 13 → 11px.
- **Label** (600, 14px): nav links, field labels, batch counts.
- **Badge** (600, 11px, 0.05em, uppercase): status tags.
- **Activity** (600, 12px, sentence case): the operation in a job or activity row, beside the status chip. Never uppercase, never a second chip.

### Named Rules
**The Two-Voice Rule.** Public Sans carries the headings (h1–h3, including record titles) and the wordmark; body, labels, and row content stay on the system face, and mono is reserved for paths, IDs, and output.

## Layout

One operator at one surface. Content is a full-width composition capped at 90rem, padded 2rem/2.5rem (1.25rem/1rem under 900px). The sticky gold header rides on top (4.25rem + 1px); below 900px it becomes a fixed two-row 6.5625rem header with the destinations moved to a scrollable second row. Pages open with the page header — title, optional description, hairline rule — then the route's own working surface. The Queue keeps its hierarchy: ready work and active jobs in two columns (1fr / 21rem, collapsing at 1050px), recent activity as collapsible sections below. Buttons, nav links, and inputs share a 44px (2.75rem) minimum.

## Elevation & Depth

Panels are flat at rest: white cards on the `#f5f5f4` ground, `#f8f8f6` toolbars and inputs, 1px hairlines for containment. Shadows serve specific roles — the gold button's seat, the floating picker, the modal — plus inset shadows used to draw a 1px inner selection outline (the pressed mode segment).

### Shadow Vocabulary
- **Button seat** (`box-shadow: 0 1px 2px #29292314`): the faint grounding shadow under primary gold buttons at rest.
- **Picker** (`box-shadow: 0 4px 14px rgb(41 41 35 / 0.1)`): the floating candidate panel on Match.
- **Modal** (Tailwind `shadow-2xl`, `0 25px 50px -12px rgb(0 0 0 / 0.25)`): floating dialogs with their dimmed backdrop.
- **Inset selection outline** (`box-shadow: inset 0 0 0 1px var(--border)`): the 1px inner edge on the pressed Batch/Focused segment.

### Named Rules
**The Flat-Panel Rule.** Surfaces are flat at rest; depth arrives as tone, hairline, and state — shadow only for its named roles above.

Dark re-points the named shadows rather than inventing new ones: the button seat becomes `0 1px 2px rgb(0 0 0 / 0.6)`, the picker `0 6px 20px rgb(0 0 0 / 0.5)`, the menu `0 10px 28px rgb(0 0 0 / 0.55)`, and the popover and tooltip take the same black family. The modal backdrop is its own token, not the text color: `rgb(41 41 35 / 0.5)` in light and `rgb(0 0 0 / 0.66)` in dark.

## Shapes

Rounding runs on four steps by role: 6px (`sm`) for buttons, inputs, checkboxes, badges, alerts, and provenance chips; 10px (`md`) for cards, panels, dialogs, and cover art; 12px (`lg`) available for enclosure rounding. A 4px corner (literal value, no token) appears only on Match's route-local elements: the review-mode segment, small row chips, compact buttons, and its dense source/catalog/picker/dialog art. The workspace writes containment with 1px hairlines. Dots are fully round. No hard offset shadows.

## Components

### Buttons
- **Shape:** 6px radius, `0.5rem 1rem` padding, 44px min-height, 14px semibold.
- **Primary:** gold fill, `#302609` ink, 1.5px `#92701c` border + micro shadow; brightens to `#ffda70` on hover, `#f4cd62` on press.
- **Secondary:** `#f8f8f6` fill, `#d7d7d0` border; hover darkens the fill and strengthens the border to `#92928a`.
- **Ghost:** transparent, secondary ink; surface fill on hover.
- **Danger:** red-wash fill, red ink, 2px red border.
- **Disabled:** every variant drops to 0.55 opacity in light and 0.7 in dark with a not-allowed cursor; the primary additionally takes the neutral surface, muted text, and border so it cannot be mistaken for an enabled secondary. In dark the primary label uses secondary ink. Labels stay visible.
- **Focus:** 3px `#705413` outline, 3px offset; loading swaps in a spinner with `aria-busy`, label stays visible.

### Navigation
- **Style:** gold bar (`#ffe08a`) with a 1px `#d7b85f` bottom edge; brand is the stacked-books mark (44px wide; 32px under 900px) plus a 20px 700 −0.025em wordmark in ink. In dark the bar is a dimmed gold `#d9b85e` with a `#b2923f` edge; links stay dark ink and the original black mark stays black.
- **Links:** 14px 600 `#302609` on gold; hover `#f3cf73`. Dark: `#302609`; hover `#c9a84a` with `#241d08` ink.
- **Active:** white chip with a 1px `#705413` border and `#292923` ink (`aria-current="page"`); Settings sits right-aligned in the same grammar. Dark uses a cream `#fff8e6` chip with `#292923` ink and a `#7a5f1f` border.
- **Focus:** dark ink `#302609` on the gold header; the page's `#f2c96d` ring stays on graphite surfaces.
- **Appearance menu:** the moon/sun/monitor control after Settings opens a top-layer popover with System, Light, and Dark. System follows `prefers-color-scheme` live; the icon and visible label reflect the stored preference. The choice is stored under `bragi.theme`, and `app.html` applies the resolved theme before first paint so a stored dark session never flashes light. A switch suppresses color transitions for one frame, so a panel cannot fade through a pale midpoint on its way to dark. The menu seats under its trigger, closes on outside click or Escape, and returns focus to the trigger after a choice.
- **Mobile:** destinations move to a horizontally scrollable second row; targets stay ≥44px. The header height is content-driven and the live `--nav-height` follows it, so sticky offsets stay correct when labels wrap at large text. Nav labels keep their width and scroll inside the gold bar rather than widening the page; the active destination is centered in that row. The appearance label collapses to its icon below 900px.

### Page Header
Title in the display face with an optional 15px secondary description (65ch) above a 1px `#d7d7d0` rule; 1.5rem below the rule. Match's head is sticky on desktop with the mode controls and one commit row on the right: the secondary **Remove…** action and the gold counted **Save N → Queue**, in the same positions in both review modes; on phones the head scrolls with the list and the two actions share a full-width row; the intro also shortens to the record-check-and-save reminder while desktop keeps the full copy. At 200% text the commit row wraps and the Save action takes a full line instead of forcing horizontal page scroll.

### Overview triage
Overview reports state and offers one move. A four-cell `<dl>` (Import · Match · Queue · Done) states the pipeline in counts and words; it is deliberately not a menu — its cells take no hover, press, or focus affordance, and the header owns route navigation. Values are stage state only: Import reports whether a source location is configured, Match and Queue report counts, and Done reports the finished total. Failed job history stays on Queue's Recent activity; the gold action is the page's single failure statement. One contextual gold button follows the strip, chosen by urgency: book errors → pending matches → ready or in-flight queue work → Import. The label carries the count and the task (`Review 16 errors`, `Match 1 book`, `Review 3 ready books`), and the summary value carries the rest of the state (`2 waiting`, `1 ready`, `Configured`). Never add a standing Import, View all, or View queue secondary: the header is the secondary. A loaded library with no books suppresses both and leaves the single Import action inside the "No books yet" empty state; a failed fetch leaves the alert and its Retry as the only action. The same ownership rule applies on every route: a disclosure or secondary region lists state, and it does not repeat an action an empty state or toolbar already owns.

### Inputs / Fields
- **Style:** `#f8f8f6` fill, 1px `#92928a` border, 6px radius, 44px min-height.
- **Focus:** border to `#292923`, 3px `#705413` focus outline; hover border `#65655a`; placeholder `#727267`.
- **Checkboxes / radios:** 16px, 6px-corner squares (circles for radios); the checked checkbox is solid dark gold `#705413` with a white tick, while the checked radio keeps a white face with a dark-gold border and dot — dark controls deliberately distinct from gold primary actions; indeterminate is a white dash on the dark-gold field.

### Manual Metadata Editor
The per-book override layer lives in a bordered record card under a 17px/700 section title. At wide desktop (≥1180px) the three groups form two working columns: **Book details** wide left; **People** and **Artwork** stacked right. Below 1180px they stack in one column. The card never nests a card inside the card; group separation is spacing and hairlines, with a 15.5px/700 group heading and 13.5px/600 field labels. Every field is a label above its control, prefilled with the current effective value; no second catalog line appears. Title and subtitle are full width. Series name, series position, and year share a 2fr/1fr/1fr row that collapses to one column at 720px. **Chapters** is a full-width section below the group grid.

- **Commit row:** A sticky toolbar under the nav (`top: calc(var(--nav-height) + 0.5rem)`) carries a text status — **All changes saved**, **Unsaved changes**, **Saving…**, **Resetting…** — plus the gold **Save manual metadata**, a conditional **Discard changes**, and **Reset to catalog**. Cmd+S or Ctrl+S saves a dirty draft. Save is disabled while clean; Reset is disabled when no override row exists. Discard and Reset confirm in place, never in a modal. Save errors render in the toolbar. On phones the actions shorten to **Save / Discard / Reset** in one 44px row; the accessible names stay full.
- **Values, not evidence:** One AbDB provenance line introduces the form. Every scalar opens with the current effective value inside its control; there is no `Title · Catalog of Shadows` line, no excerpt above the description, and no per-field `aria-describedby` baseline. People and genres are always editable, prefilled from the catalog; an empty list shows a plain empty line and its add control. Description lives only in the textarea, capped at 65ch. Clearing a tag adds a quiet **Tag omitted** annotation beside that field's label.
- **Cover state:** The summary distinguishes **Catalog cover** from **No catalog cover** from actual catalog-art availability; the catalog radio reads **Catalog cover (none)** when no art exists. Uploaded artwork, Cover from URL, and No cover in output keep their states.
- **Tag removal:** A single **Tag removal** disclosure sits in the sticky commit block with **Output preview**, with its count on the same line. The panel opens to four grouped columns on wide desktops (2 on tablets, 1 on phones) and scrolls within a 14rem cap. Only affected field labels carry a quiet **Tag omitted** annotation; unaffected fields stay free of tag chrome. Chapter removal is disabled while a non-empty custom chapter list exists, with the Chapters section's **Remove chapter tags** as the recovery.
- **Output preview:** On desktop the engine-backed path sits in the sticky commit block under the status, labeled **Output preview** and not in a live region. On phones the status and commit actions stay sticky while the output preview and the tag-removal control move into normal flow below them. **Cover** is a 3rem art thumbnail with a summary and a **Change cover** disclosure.
- **Chapters:** Always editable, not a disclosure. The first five rows render below a compact **# / Title / Start / Duration** header; **Show N more chapters** expands the list and **Show first 5 chapters** collapses it. Each desktop row is one line: order, title, start, duration, and a right-aligned up/down/remove group. The order number is the drag handle; Alt+ArrowUp and Alt+ArrowDown move the focused chapter one position. **Offset all** applies a signed h:mm:ss or millisecond shift to every start, with starts clamped at zero. **Use catalog chapters** appears only when a chapter edit is staged. On phones the row becomes three lines: full-width title, start and duration, then the action group on the right.
- **Entry points:** Ready queue rows and the focused match source header carry an **Edit metadata** link to `#manual-metadata`. The queue is post-save; the match link opens a new tab so unsaved match choices survive. The hash opens the collapsed disclosure and offsets it below the sticky nav.
- **Mobile:** One column; labels above full-width controls; the series/year row stacks; the **Tag removal** disclosure moves with the output preview into normal flow below the sticky commit row and opens to a two-column checkbox grid; chapter rows become three lines with the action group on the last; the sticky status/commit bar stays under the fixed nav while the output preview and tag removal scroll.

### Status Badge
11px 600, 0.05em uppercase, 1.5px border, 6px corner (`rounded-sm`), 12px icon + word, never color alone: pending (graphite) · processing (amber) · done (green) · error (red) · ready (gold wash + strong border). A job row carries exactly one chip: the status. A done record whose author or narrator is still missing adds the secondary line **Processing is complete. Metadata is still incomplete.** The badge names the job outcome; the line names the remaining gap. A missing catalog link alone is provenance, not incomplete credit metadata, and does not add the line.

### Activity Label
Sentence case, 12px 600, `--text-secondary`, no fill, border, or uppercase. It names what happened (`M4B merge`, `Metadata update`, `Import`) beside the status chip, which names the outcome; the two are one wrapping unit, so a long book title never separates operation from state. Unknown stored actions read "Unknown action" rather than being guessed as merges. Use the shared `JobActionLabel` component; never restyle it per route.

### Job Timing
Queue cards and book-record job history list Started, Done, Created, and the duration in one `dl` row: 11px+ uppercase labels on the dense-row tier, 12px tabular values. Before a job starts — including one cancelled while waiting — the duration is labelled **Queued** and measures time since creation; once processing starts it is **Elapsed**. Active durations tick once per second; finished ones keep seconds under an hour (`4m 30s`) and step to hours and minutes above (`27h 14m`).

### Live Job Card
Active Queue jobs use the ready-row grammar — 3rem cover, title, author — then the status chip and action label. Running jobs lead the active list; queued jobs follow in queue order, and a book with an active job stays out of the ready list. While running, a 4px indeterminate rail in the amber state pair (`#dfc58d` track, `#80530b` segment) sits at the card top, a sentence-case stage line names m4b-merge's current phase, and the log streams below it, pinned to its newest line until the operator scrolls up; it re-pins when they return to the bottom. The log is keyboard-focusable and scrollable without a pointer. Destination shows the path the engine reports (the per-job `.tmp` segment removed) or the completed `output_file`; before that path exists, the queue-time snapshot is labelled **Output profile**, never Destination. Under reduced motion the rail is removed; stage text, badge, and log remain.

### Alert
`role="alert"` panel, 2px state border, 14px copy, 14px padding; success/warning/error take their state washes; Retry is a dark-gold text action. Per-row lookup and search failures also use `role="alert"`. The Technical detail disclosure keeps a 24px minimum target.

### Mode Toggle
Segmented pair (Batch / Focused) on Match: `#f8f8f6` track, 1px border, 6px outer / 4px inner radius; the pressed segment takes the pale gold `#fff4d3` fill with a 1px inset hairline.

### Match batch row
Each continuous row compares **Source → Proposed match**. The quieter source column shows local art when present, a two-line folder identity, and a disclosure for the complete identity/path. The wider proposed region leads with catalog cover/title and author, followed by labeled narrator/runtime, publisher, release date, language, and supplied disambiguation. Missing evidence reads "Unavailable". An output-name preview follows the catalog data, with full path and processor-path caveat in a disclosure; missing configuration retains its Settings action. On phones the source becomes a neutral strip above a full-width seam and downward direction cue; each complete source/proposed/footer entry has its own boundary and 16px page-ground gap. Local art is omitted only in batch, not focused review. Edition evidence remains visible rather than clipped to recover row density. A separate footer holds Include in save, quiet Review, and More. The bar retains `N ready · M of X books included`.

### Match state and evidence
Loading, lookup/edition errors, low-confidence/unmatched records, and exclusion remain explicit text. A small unboxed evidence label beside **Proposed match** expresses selection evidence: neutral "Title suggestion" / "Chosen manually" today; a supplied verified book relationship remains neutral and edition-unverified, while green is reserved for complete, conflict-free, explicitly verified edition identity. No numeric confidence is invented. AbDB remains the separate provenance link.

The existing **Source details** disclosure includes source read status and independent evidence details, without another dropdown or a per-field actions row. The server states the real read status from the stored snapshot, and a candidate-scoped report resolves the source's identifiers and per-field values against the selected record. The report must match requested and loaded book/release IDs before any verification or comparison is shown. Changing selection removes stale verification immediately. Supplied source-backed matches use a subtle check, duration-close an approximation, and disagreement an amber warning. Unavailable fields remain quiet; a supplied incomparable runtime uses a neutral information indicator, never a check or conflict warning. Origin labels share the Proposed match header's vertical alignment and open real explanations on hover, focus, or tap. Tooltips contain a verdict plus a short meaning or minimal source/catalog comparison, with no fixture commentary, raw IDs, provenance, or extraction diagnostics. Exact ID explanations distinguish book from edition identity. Runtime comparisons with supplied numeric measurements separate Source and Catalog into aligned rows, show longer/shorter direction, and display a minute-only difference. Exact equality and sub-minute gaps stay neutral. Minute-rounded inputs carry ±30-second uncertainty: overlapping or touching ranges say "Rounding overlap" without direction, while separated ranges use outward whole-minute bounds. Severity uses the minimum supported gap: 1–4 minutes small, 5–9 noticeable, 10–29 moderate, 30–59 large, and 60+ very large; these presentation bands never change matching confidence or eligibility. Larger gaps progress from ink to amber to red, with stronger weight for very large differences. Unknown precision cannot produce a numeric difference; formatted-only evidence keeps its existing source/catalog comparison. Full reasons and provenance remain in Source details. Hovering or focusing Conflicting evidence lists the differing fields or identifiers; a conflicting field's full value and indicator open separate, aligned Source and Catalog rows, matching the runtime comparison layout. Long text values wrap within the popup without mixing source and catalog values. Incomparable runtime states whether the source duration is unavailable or cannot be compared. The unboxed explanation triggers also support tap and Escape, while Source details retains the full disclosure. Inline evidence labels carry a dotted underline and a transparent hit area that meets the 24px target without boxing the field; the per-field agreement checks stay unchanged. Read errors and unresolved/not-found/failed identifier lookups remain distinct. Source and selected values, provenance, and reasons are available without hover. The report is derived server-side from the stored source snapshot and the selected catalog record; the client only requests it and renders it.

### Match focused comparison
Keep the source index and the full selected catalog record's cover, title, metadata grid, and description. Previous/position/Next sits above the comparison. Source identity immediately precedes Proposed match; inclusion, navigation, and removal never interrupt those two data regions. Output preview is an integrated neutral comparison footer. Narrator/runtime values lead the metadata hierarchy; release date follows, with publisher/language quieter but visible. Inclusion and More stay visible outside the comparison. A single **Change book or edition** disclosure contains edition choice, candidate selection, and search; matched records start collapsed, while unmatched/error records expose recovery. Source art remains visible on phones. Choosing a source in the phone index, or Review from a batch row, scrolls and focuses the inspector below the sticky navigation; desktop keeps the two-column view. The focused Proposed match header carries the same direction cue as batch. Counted Save remains batch-wide in either review mode.

### Batch removal (Match)
The row checkbox only means "include in this save" and never authorizes a delete; unchecked ready rows sit dimmed and say "Excluded from save". The secondary **Remove…** action lives in the head's commit row and opens the native dialog "Remove sources": a checkbox list of every source (source art, folder name, an optional parent-folder breadcrumb when two sources share a name, and a "Matched as" record line or match state) starts empty, or with the failed survivors after a retry, above a tri-state "Select all sources" and an "N of M selected" count. Picked rows take the pale-gold selection wash. When two sources share a name, the row's breadcrumb and the checkbox's accessible name carry the distinguishing parent context; unique names keep the compact row. The dialog lead states that records are deleted and files on disk are not touched; the footer's red "Remove N records" action is disabled until at least one source is checked. The dialog owns the destructive selection, so the include boxes stay untouched. While the sequential deletes run, the close X, Cancel, select-all, rows, and commit are disabled (the X mutes to 50%), Escape is refused, and the page's mode switch, Save, include boxes, and per-row actions are disabled; focus returns to the Remove… trigger when it ends. A partial failure closes the dialog, keeps exactly the survivors checked, reports the count and cause in the alert above the list, and focuses Retry, which reopens with the survivors preselected. Per-source Remove lives in the native auto-popover More control and still opens an inline two-step confirmation; Cancel restores focus to More.

### Provenance Tag
"AbDB" chip: `#f8edf5` fill, 1px `#dcc2d5` border, `#8a286d` 12px 600 uppercase; hover draws the full-provenance border; the full "AudiobookDB" label is secondary ink, un-cased. An anchor when a record URL exists. Match uses an unboxed magenta AbDB wordmark with an external-link icon instead of the chip, separating provider provenance from internal actions.

### Missing Release Handoff
When an active source has no usable catalog record, Match offers a quiet handoff instead of a dead end: **Missing from AudiobookDB?** It links to `https://audiobookdb.org/add`, prefilled with the source ASIN only when the source metadata pass was complete and exactly one valid ASIN was detected. The block sits under the no-match message, separated by a 1px hairline, and uses the primary 14px/44px action. Batch no-match/low rows use a compact 13px inline link with a 24px desktop / 32px phone target; the focused search repeat and wrong-match footer use a 13.5px action with a 32px desktop / 44px phone target. The focused search repeat and the wrong-match footer use the short visible label “Add to AudiobookDB”; the batch no-match rows carry the sentence label “add it to AudiobookDB”; the block carries the full “Add this audiobook…” phrase, the ASIN, and its provenance. The wrong-match footer describes the source audiobook, never an edition of the selected record. The ASIN is mono and paired with its provenance ("from the file's tags" / "from the source name"). With no ASIN, several ASINs, an incomplete pass, or unknown evidence, the link opens the bare add page and the copy says why; no identifier is guessed. The action is a real anchor with `target="_blank"`/`rel="noopener noreferrer"`, the shared dark-gold link color and focus ring, and a visible new-tab/sign-in note. The source ASIN is read-only and distinct from `books.asin`, the matched catalog ASIN used by processing. Copy asks whether the release is missing; it never asserts absence from a failed title search. The external page remains the authority on duplicates and moderation.

### Cover Art
Square always: 3rem row thumbnails (6px corner) and the 16rem record-page hero (10px). The placeholder spine stands in for missing art — never a stretched image. Match's dense rows keep a route-local compact grammar instead: 32–56px source, catalog, picker, and dialog art with the 4px route-local corner, and the diagonal split placeholder. The split needs two distinct tones in both appearances; in dark it uses `--elevated` against `--border`, never two values that resolve to the same gray.

### Settings commit bar
The Settings form ends with a sticky commit bar at the viewport bottom: panel fill, 1px top border, 0.75rem/1.25rem padding, and the primary **Save settings** plus its live result region. It stays reachable while the long form scrolls. Helper copy is capped at 60ch; the output-format preview label uses `text-wrap: pretty` and a short lead sentence so a single word cannot be stranded on its own line.

## Do's and Don'ts

### Do:
- **Do** keep the chrome gold: the light top bar and primary actions on `#ffe08a` with `#302609` ink, and selection in the pale wash `#fff4d3`. At night the bar becomes dimmed gold `#d9b85e` and the wash `#4a3d18`, while primary actions keep the brand-gold fill.
- **Do** keep both appearances on the same token names and control geometry; only the values change.
- **Do** keep System live to `prefers-color-scheme` and apply the stored appearance before first paint.
- **Do** draw secondary actions and page focus from the gold/graphite family: `#705413` in light, `#e8c873` with a `#f2c96d` ring on graphite in dark, always at 3px outline and 3px offset. On the gold header, focus uses dark ink `#302609`.
- **Do** build work surfaces neutral: `#ffffff` panels on the `#f5f5f4` ground in light, `#1f1f1a` panels on `#171713` in dark, with 1px hairlines and radii within the 4–12px scale by role.
- **Do** render StatusBadge as glyph + word + color (never color alone), and label absent state plainly ("No catalog match", "details unavailable") — never hidden.
- **Do** collapse all animation under `prefers-reduced-motion` (shimmer, transitions, chase).
- **Do** keep the original develop branding: the stacked-books mark at `/images/logo-small-black.svg`, `favicon.ico`, and the Public Sans OFL license living beside the font file.
- **Do** pair the status chip with a quiet sentence-case activity label, grouped so a long title never separates operation from outcome.
- **Do** keep removal explicit: the include-in-save box never deletes, and the red remove action always opens a confirmation dialog that lists every affected item before records are deleted, while files on disk stay untouched — Match's head action reads “Remove…”, the Books bulk-bar button reads “Remove” (and “Removing n of m…” while deletes run), and each Queue ready row carries an **Unqueue** action (send back a stage) and a **Remove…** action (open the confirm-only dialog, scoped to that one book). Queue's selection also raises a bulk bar — **Unqueue selected**, **Remove selected…**, **Clear** — over the checked set, so the row checkbox stays an include-only control. The Books catalog's and Queue's confirm-only dialogs are one shared `RemoveBooksDialog` component (on the shared `Modal` and `Button`) that lists the affected book titles, because the row checkboxes already made that selection; Match's dialog stays separate because there the dialog owns its own destructive selection. A failed delete keeps the dialog open with the survivors and shows the failure inside it. The page alert's Retry reopens the dialog with the survivors. The delete runs only after the operator confirms again.
- **Do** state a ready row's save exclusion in words ("Excluded from save") and keep the bar's ready/included count visible; dimming alone is never the state.
- **Do** offer the AudiobookDB add handoff only with validated, unambiguous source evidence; when no single ASIN is available, say so and open the bare add page.
- **Do** keep the source ASIN separate from the matched catalog ASIN; a missing-release handoff never changes what processing receives.
- **Do** keep controls honest: disable Save while clean and Reset when no override row exists, and keep the saved/unsaved status visible in the commit row.
- **Do** keep every manual-metadata field prefilled with the current effective value, including on phones, and give each tag-removal checkbox a field-specific accessible name.
- **Do** name the omitted fields in the **Tag removal** summary and annotate only affected field labels; leave unaffected rows free of tag chrome.
- **Do** distinguish **Catalog cover** from **No catalog cover**, and keep only status and commit sticky on phones while the output preview and tag removal scroll in flow.
- **Do** disable the removal dialog's close control while deletes run — no visible control may be dead.

### Don't:
- **Don't** hardcode a light surface, ink, border, or shadow in a route style; route CSS reads the shared tokens so both appearances inherit it.
- **Don't** use the text color as a modal scrim or a shadow tint; the scrim and named shadows have their own theme tokens.
- **Don't** reintroduce tape-editor framing — no station rail, equipment, meters, tape strips, or kickers/eyebrows; the Merge Bench vocabulary is retired.
- **Don't** style focus, selection, or secondary state blue or cobalt.
- **Don't** use shadow for decorative depth — it has named roles (button seat, picker, modal, inset selection outline); and keep radii to the 4-step scale.
- **Don't** redraw, replace, or invent the logo or favicon.
- **Don't** give a job operation its own chip or uppercase it; the status is the row's only chip, and an unknown stored operation is never guessed as a merge.
- **Don't** render raw JSON in operator-facing errors — the sentence walks the payload; the raw data stays under the ErrorDetail expander.
- **Don't** claim a failed title search proves a book is missing; ask, hand off the known ASIN, and let AudiobookDB resolve duplicates.
- **Don't** hide the AudiobookDB add handoff behind a hover-only tooltip or prefill an ambiguous/incomplete ASIN.
- **Don't** use a colour-only “Clear tag” button or repeated unlabeled tag actions; the checked mark and field-specific label carry the state.
- **Don't** reduce omission state to a count alone or repeat a tag control beside every field; name the fields and annotate only what is affected.
- **Don't** wrap record sections in nested bordered cards; the record card is the only container.
