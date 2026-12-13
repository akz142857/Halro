import { readFileSync, readdirSync, statSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join, relative } from "node:path";
import { describe, expect, it } from "vitest";

const read = (rel: string) => readFileSync(fileURLToPath(new URL(rel, import.meta.url)), "utf8");

/**
 * The declarations of a top-level rule, with comments stripped.
 *
 * The stripping is the point. An assertion that reads a raw rule body is
 * satisfied by prose: this file held `.resource-card-actions` to
 * `margin-top: auto` long after that declaration was replaced, because the
 * comment explaining the replacement still spelled the words out. The one
 * assertion guarding where the action bar sits was guarding a sentence, and it
 * stayed green through the change it existed to catch.
 */
function ruleBody(css: string, selector: string): string | undefined {
  const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const body = css.match(new RegExp(`^${escaped} \\{([^}]*)\\}`, "m"))?.[1];
  return body === undefined ? undefined : body.replace(/\/\*[\s\S]*?\*\//g, "");
}

/** Custom-property names declared (left of `:`) in a CSS file. */
function declaredTokens(css: string): Set<string> {
  const names = new Set<string>();
  for (const match of css.matchAll(/(--[a-z0-9-]+)\s*:/gi)) names.add(match[1]);
  return names;
}

function tokenValues(css: string): Map<string, string> {
  const values = new Map<string, string>();
  for (const match of css.matchAll(/(--[a-z0-9-]+)\s*:\s*([^;]+);/gi)) values.set(match[1], match[2].trim());
  return values;
}

function resolveColor(name: string, values: Map<string, string>): string {
  let value = values.get(name) || "";
  const seen = new Set<string>();
  while (value.startsWith("var(")) {
    const next = value.match(/^var\((--[a-z0-9-]+)\)$/i)?.[1];
    if (!next || seen.has(next)) break;
    seen.add(next);
    value = values.get(next) || "";
  }
  return value;
}

function luminance(hex: string): number {
  const channels = [1, 3, 5].map((start) => Number.parseInt(hex.slice(start, start + 2), 16) / 255)
    .map((value) => value <= 0.04045 ? value / 12.92 : ((value + 0.055) / 1.055) ** 2.4);
  return 0.2126 * channels[0] + 0.7152 * channels[1] + 0.0722 * channels[2];
}

function contrast(first: string, second: string): number {
  const [lighter, darker] = [luminance(first), luminance(second)].sort((a, b) => b - a);
  return (lighter + 0.05) / (darker + 0.05);
}

describe("design system themes", () => {
  const dark = read("./design-system/themes/dark.css");
  const light = read("./design-system/themes/light.css");

  it("declares an identical token key set in Light and Dark", () => {
    const darkTokens = [...declaredTokens(dark)].sort();
    const lightTokens = [...declaredTokens(light)].sort();
    expect(lightTokens).toEqual(darkTokens);
  });

  it("sets color-scheme per theme so native controls match", () => {
    expect(dark).toMatch(/color-scheme:\s*dark/);
    expect(light).toMatch(/color-scheme:\s*light/);
  });

  it("applies Dark to the bare :root so unauthenticated pages default to Dark", () => {
    expect(dark).toMatch(/^:root,\s*$/m);
    expect(light).not.toMatch(/^:root[,{\s]/m); // light only under [data-appearance="light"]
  });

  // This list is the specification in `docs/design-system/foundations.md` and
  // the parent plan's §9.5, NOT an inventory of what happens to be declared.
  // Written the other way round it can only catch a token being deleted; it can
  // never report a role the specification asked for and nobody built.
  // `--color-status-unknown-*`, `--color-action-disabled*` and
  // `--color-text-link` arrived here when VS-13, VS-14 and VS-15 closed; they
  // were listed as findings, not declared as unused tokens, while they waited.
  it("declares the specified semantic color roles", () => {
    const required = [
      "--color-canvas",
      "--color-surface-default",
      "--color-surface-subtle",
      "--color-surface-raised",
      "--color-surface-overlay",
      "--color-text-primary",
      "--color-text-secondary",
      "--color-text-tertiary",
      "--color-text-inverse",
      "--color-border-default",
      "--color-border-strong",
      "--color-action-primary",
      "--color-accent",
      "--color-action-primary-hover",
      "--color-focus-ring",
      "--color-status-success-text",
      "--color-status-warning-text",
      "--color-status-danger-text",
      "--color-status-info-text",
      "--color-status-neutral-text",
      "--color-status-neutral-surface",
      "--color-status-neutral-border",
      "--color-status-unknown-text",
      "--color-status-unknown-border",
      "--color-action-disabled",
      "--color-action-disabled-border",
      "--color-text-link",
      "--color-chart-series-1",
      "--color-chart-series-2",
      "--color-chart-grid",
      "--color-chart-axis",
      "--color-chart-tooltip",
    ];
    const darkTokens = declaredTokens(dark);
    for (const token of required) expect(darkTokens.has(token), token).toBe(true);
  });

  // A declared token nobody reads is the failure mode this system is most prone
  // to: the specification grows a name, the gate that lists required names goes
  // green, and no pixel on the console changed. The raw-value ratchet catches a
  // literal arriving in business CSS; nothing caught a role arriving with no
  // call site. This does, and it is exact in both directions — consuming one of
  // these means deleting its line here, so the list can only shrink.
  //
  // Everything on it is a role the specification requires (`--color-text-inverse`,
  // `--color-surface-overlay`, `--color-status-*-icon`)
  // or a shell constant a page has not needed yet. The status *-icon entries are
  // the tail of the four-part status pattern: success, warning and danger draw an
  // icon, info, neutral and unknown do not yet. None of them is licence to add
  // another.
  const reviewedUnconsumedRoles = [
    "--color-chart-tooltip",
    "--color-status-info-icon",
    "--color-status-neutral-icon",
    "--color-status-unknown-icon",
    "--color-surface-overlay",
    "--color-text-inverse",
    "--layout-content-max-width",
  ];

  it("declares no semantic role the product never reads", () => {
    // Held in a variable, not written as a literal: Vite rewrites a literal
    // new URL("./x", import.meta.url) into an asset URL, which is not a path.
    const anchor = "./styles.css";
    const sourceRoot = dirname(fileURLToPath(new URL(anchor, import.meta.url)));
    const files: string[] = [];
    const walk = (dir: string) => {
      for (const entry of readdirSync(dir)) {
        const full = join(dir, entry);
        if (statSync(full).isDirectory()) walk(full);
        else if (/\.(css|ts|tsx)$/.test(entry) && !entry.includes(".test.")) files.push(full);
      }
    };
    walk(sourceRoot);

    const css = files.filter((file) => file.endsWith(".css")).map((file) => readFileSync(file, "utf8")).join("");
    // TrendChart reads chart roles through getPropertyValue, not var(), so a
    // bare name in a module counts as a call site.
    const code = files.filter((file) => !file.endsWith(".css")).map((file) => readFileSync(file, "utf8")).join("");
    const consumed = new Set([
      ...Array.from(css.matchAll(/var\(\s*(--[a-z0-9-]+)/g), (match) => match[1]),
      ...Array.from(code.matchAll(/(--[a-z0-9-]+)/g), (match) => match[1]),
    ]);

    const roles = new Set<string>();
    for (const source of [read("./design-system/tokens.css"), dark, light]) {
      for (const token of declaredTokens(source)) {
        if (/^--(color|type|layout|control)-/.test(token)) roles.add(token);
      }
    }

    const unconsumed = [...roles].filter((token) => !consumed.has(token)).sort();
    expect(
      unconsumed,
      "a role with no call site: consume it and delete its line from reviewedUnconsumedRoles, or do not declare it",
    ).toEqual(reviewedUnconsumedRoles);
  });

  it.each([
    ["Dark", dark],
    ["Light", light],
  ])("keeps %s text and key boundaries at WCAG AA contrast", (_name, theme) => {
    const primitives = tokenValues(read("./design-system/tokens.css"));
    const values = new Map([...primitives, ...tokenValues(theme)]);
    // The raised surface is here because it is what a card is painted on, and
    // leaving it out meant the check could not see the card at all: text that
    // cleared AA on the canvas sat at 4.46:1 on a tile, and every assertion
    // passed. A surface the product renders text on belongs in this list.
    const surfaces = ["--color-canvas", "--color-surface-default", "--color-surface-raised"];
    const textTokens = [
      "--color-text-primary",
      "--color-text-secondary",
      "--color-text-tertiary",
      "--color-action-primary",
      "--color-status-success-text",
      "--color-status-warning-text",
      "--color-status-danger-text",
      "--color-status-info-text",
      "--color-status-unknown-text",
      "--color-action-disabled",
      "--color-text-link",
    ];
    for (const foregroundToken of textTokens) {
      for (const backgroundToken of surfaces) {
        const foreground = resolveColor(foregroundToken, values);
        const background = resolveColor(backgroundToken, values);
        expect(contrast(foreground, background), `${foregroundToken} on ${backgroundToken}`).toBeGreaterThanOrEqual(4.5);
      }
    }
    for (const backgroundToken of surfaces) {
      const border = resolveColor("--color-border-strong", values);
      const background = resolveColor(backgroundToken, values);
      expect(contrast(border, background), `strong border on ${backgroundToken}`).toBeGreaterThanOrEqual(3);
    }
    // A floor says every level is legible; it does not say they are in order.
    // Light had tertiary darker than secondary — both above 4.5, so the floor
    // passed while the third level of the hierarchy outranked the second.
    for (const backgroundToken of surfaces) {
      const background = resolveColor(backgroundToken, values);
      const primary = contrast(resolveColor("--color-text-primary", values), background);
      const secondary = contrast(resolveColor("--color-text-secondary", values), background);
      const tertiary = contrast(resolveColor("--color-text-tertiary", values), background);
      expect(secondary, `secondary vs primary on ${backgroundToken}`).toBeLessThanOrEqual(primary);
      expect(tertiary, `tertiary vs secondary on ${backgroundToken}`).toBeLessThanOrEqual(secondary);
    }
  });

  // The colour layer is a contract the tests enforce; the size layer is not.
  // --space-* and --radius-* are declared and almost never consumed, so spacing
  // is decided by hand at every call site. Converting 748 values in one change
  // would be a rewrite of every layout with no way to verify it, so this is a
  // ratchet instead: the count may fall, never rise. Lower the baseline as you
  // convert; a rise means a new hand-picked value went in beside a token that
  // already says the same thing.
  //
  // The baseline was written as 758 when the ratchet was added, while the file
  // actually held 754 — four units of slack that later commits spent without
  // anyone deciding to. It is now the exact count, so any new hand-picked value
  // fails and lowering it is a deliberate edit.
  //
  // 743 → 724 when the resource-list row spec moved row padding, column gap and
  // cell gaps onto --resource-row-* / --space-* tokens.
  //
  // resource-list.css is counted alongside styles.css, and contributes zero.
  // The ratchet used to read the business stylesheet alone, which was the whole
  // file when it was written; once a design-system stylesheet started owning
  // spacing that pages had declared by hand, reading only styles.css would have
  // scored a value as converted for moving out of the file the count is taken
  // from. A stylesheet that owns spacing has to be inside the ratchet, or the
  // next one to own some is where the hand-picked values go.
  // Asserted exactly, not as a ceiling. Twice now the baseline has been left
  // above the real count — four units the first time, twenty-six the second —
  // and both times the slack was spent by later commits that added hand-picked
  // values and stayed green. A ceiling only ratchets if someone remembers to
  // lower it; an exact count makes every change to it deliberate, in both
  // directions.
  // 699: the failed-request fact grid's `gap: 1px`. Raised deliberately. It is
  // the hairline-separator idiom .metric-grid and .provider-technical-details
  // already use — a one-pixel gap over a border-coloured background draws the
  // rules between cells — and there is no spacing token for a hairline, because
  // it is a border expressed as a gap rather than a spacing decision.
  // 699 → 693 when the responsive shell, tabs and page header stopped
  // hand-picking spacing and moved it onto shared layout/touch roles.
  // 693 → 692 when the Provider condition absorbed the separately spaced
  // inline test result and removed that one-off action margin.
  // 692 → 691 when the page gutter and bottom safe space became
  // --layout-page-inline / --layout-page-block-end.
  // 691 → 679 as concise page headers, forms and the workbench adopt spacing tokens.
  // 679 → 669 as the task-focused developer workbench adopts shared spacing.
  // 669 → 663 as the account disclosure adopts shared spacing.
  // 663 → 662 after removing the route's separate test-control margin.
  // 662 → 658 after consolidating the responsive provider grid.
  const bareSizeValueBaseline = 658;

  it("does not add bare spacing or radius values beyond the current baseline", () => {
    const styles = read("./styles.css") + read("./pages/ProjectAIIntegration.css") + read("./design-system/resource-list.css") + read("./design-system/resource-card.css");
    const declarations = styles.matchAll(
      /\b(?:gap|row-gap|column-gap|padding|padding-top|padding-right|padding-bottom|padding-left|margin|margin-top|margin-right|margin-bottom|margin-left|border-radius|inset)\s*:\s*([^;{}]*)/g,
    );
    const bare: string[] = [];
    for (const declaration of declarations) {
      bare.push(...(declaration[1].match(/(?<![\w.-])\d+px/g) ?? []));
    }
    expect(bare.length, "converted a value? lower the baseline. added one? use a token").toBe(bareSizeValueBaseline);
  });

  it("keeps governance attempt metrics stacked beneath their labels", () => {
    const rule = ruleBody(read("./styles.css"), ".governance-attempts dl > div");
    // The global `dl div` rule is a horizontal fact-row layout. Attempt metrics
    // are cards instead: without this local override, the token total and its
    // input/output breakdown drift into unrelated positions across the row.
    expect(rule).toMatch(/display:\s*grid/);
    expect(rule).toMatch(/align-content:\s*start/);
    expect(rule).toMatch(/justify-content:\s*stretch/);
    expect(ruleBody(read("./styles.css"), ".governance-attempts dd")).toMatch(/text-align:\s*left/);
    expect(ruleBody(read("./styles.css"), ".governance-token-breakdown-group")).toMatch(/padding:\s*0/);
    expect(ruleBody(read("./styles.css"), ".governance-token-breakdown")).toMatch(/padding:\s*0/);
  });

  it("keeps Run facts in compact label-over-value cells", () => {
    const rule = ruleBody(read("./styles.css"), ".governance-run-facts > div");
    expect(rule).toMatch(/display:\s*grid/);
    expect(rule).toMatch(/justify-content:\s*stretch/);
    expect(ruleBody(read("./styles.css"), ".governance-run-facts dd")).toMatch(/text-align:\s*left/);
  });

  it("keeps gateway key permissions grouped with full-row touch targets and visible focus", () => {
    const css = read("./styles.css");
    expect(ruleBody(css, ".gateway-key-scope-checks")).not.toMatch(/display:\s*flex/);
    expect(ruleBody(css, ".gateway-key-scope-option")).toMatch(/min-height:\s*var\(--control-touch-block-size\)/);
    expect(ruleBody(css, ".gateway-key-scope-option:focus-within")).toMatch(/outline:.*var\(--color-focus-ring\)/);
    expect(ruleBody(css, ".gateway-key-scope-heading")).toMatch(/flex-wrap:\s*wrap/);
    expect(ruleBody(css, ".gateway-key-scope-description")).toMatch(/overflow-wrap:\s*anywhere/);
  });

  // tokens.css states a 12px floor because CJK glyphs lose stroke separation
  // below it at 1x. For a long time that was a comment and nothing else: the
  // business stylesheet carried 106 declarations under the floor, and the pages
  // that needed reading most — the audit timeline, System Config, the developer
  // workbench — were the ones densest in 10px text. This is not a ratchet. A
  // size under the floor is a defect, so the bound is zero, and an exception has
  // to be argued for here rather than added quietly at a call site.
  const typeFloorPx = 12;

  /**
   * Absolute font sizes declared by `font-size` or the `font` shorthand. Sizes
   * reached through var(--font-size-*) resolve inside the design system and are
   * checked by the token assertion below instead.
   */
  function absoluteFontSizes(css: string): { declaration: string; px: number }[] {
    const sizes: { declaration: string; px: number }[] = [];
    for (const match of css.matchAll(/\bfont(?:-size)?\s*:\s*([^;{}]+)/g)) {
      const declaration = match[1].trim();
      // The size is the only length a font declaration carries: a `font`
      // shorthand's line-height is unitless here, and weight and family are not
      // lengths at all.
      for (const length of declaration.matchAll(/(?<![\w.-])(\d*\.?\d+)(px|rem)(?![\w-])/g)) {
        const amount = Number(length[1]);
        sizes.push({ declaration, px: length[2] === "px" ? amount : amount * 16 });
      }
    }
    return sizes;
  }

  it("declares the type floor as a token so business CSS has something to reach for", () => {
    const tokens = tokenValues(read("./design-system/tokens.css"));
    expect(tokens.get("--font-size-xs")).toBe(`${typeFloorPx}px`);
    expect(tokens.get("--type-page-title-size")).toBe("32px");
    expect(tokens.get("--type-page-title-size-compact")).toBe("28px");
    expect(tokens.get("--control-touch-block-size")).toBe("44px");
  });

  it("declares no visible text below the type floor in business CSS", () => {
    const styles = read("./styles.css") + read("./pages/ProjectAIIntegration.css");
    const below = absoluteFontSizes(styles)
      .filter((size) => size.px < typeFloorPx)
      .map((size) => size.declaration);
    expect(below, `font sizes below ${typeFloorPx}px: ${below.join(" | ")}`).toEqual([]);
  });

  // Body and control text must use the six-level type scale. A small explicit
  // allowlist keeps display headlines and glyph-only marks reviewable without
  // pretending their responsive/art-directed sizes are ordinary body tokens.
  // Adding an exception is therefore a design-system decision in this test,
  // not a literal that can arrive unnoticed in business CSS.
  const nonScaleTypeAllowlist = new Map<string, string[]>([
    [".brand strong", ["font:var(--font-weight-bold) 14px/1.2 var(--mono)"]],
    [".custody-summary-primary h2", ["font-size:25px"]],
    [".system-card h3", ["font-size:20px"]],
    [".login-story > div > p:last-child", ["font-size:16px"]],
    [".count", ["font:20px var(--mono)"]],
    [".empty-mark", ["font:20px var(--mono)"]],
    [".first-run-action-arrow", ["font:var(--font-weight-medium) 1rem/1 var(--mono)"]],
  ]);

  it("keeps business font sizes on type tokens or the reviewed allowlist", () => {
    const styles = read("./styles.css");
    const offenders: string[] = [];
    for (const rule of styles.matchAll(/([^{}]+)\{([^}]*)\}/g)) {
      const selector = rule[1].trim();
      for (const declaration of rule[2].matchAll(/(?:^|;)\s*(font(?:-size)?)\s*:\s*([^;]+)/g)) {
        const property = declaration[1];
        const value = declaration[2].trim();
        if (value === "inherit" || value.includes("var(--font-size-") || value.includes("var(--type-")) continue;
        const normalized = `${property}:${value}`;
        if (!(nonScaleTypeAllowlist.get(selector) ?? []).includes(normalized)) {
          offenders.push(`${selector} { ${normalized} }`);
        }
      }
    }
    expect(offenders, `unreviewed type sizes:\n${offenders.join("\n")}`).toEqual([]);
  });

  // 400/500/600/800 are the four weights the system has. The stylesheet also
  // carried 650, 700, 750 and 900, written by hand at individual call sites.
  // 650 is the instructive one: it renders here because the macOS system face is
  // variable, and on a Windows CJK face it snaps to 600 or 700 — a platform
  // difference nobody sees while developing. Naming the token instead means the
  // weight is a decision the design system made once.
  // opacity fades a control against whatever it happens to sit on, so its
  // contrast is a property of the backdrop rather than of the rule. That is how
  // the Developer response-mode toggle reached 1.90:1 on Light and 2.66:1 on
  // Dark while four sibling rules using the same idiom sat between 4.02 and
  // 6.93 — nothing about the declaration says which you will get. A disabled
  // foreground is named instead, and the contrast assertion holds it.
  //
  // The exception is a native checkbox: it carries no text to render illegible,
  // and the user agent already draws its own disabled state.
  const opacityDisabledAllowlist = [".capability-option.unavailable input:disabled"];

  // The defect this guards is fall-through, not a wrong colour: the panel styled
  // `complete` and left `partial` and `unknown` to inherit a base that was
  // already painted warning. Two different facts about a cost figure then made
  // the same statement. A base that carries no status treatment is what stops
  // it happening again — a fourth state added later renders unstyled and
  // visible, rather than silently borrowing whichever treatment the base holds.
  it("gives each completeness state its own status treatment", () => {
    const styles = read("./styles.css");
    const families = (selector: string) =>
      new Set(Array.from((ruleBody(styles, selector) ?? "").matchAll(/--color-status-([a-z]+)-/g), (match) => match[1]));

    expect(families(".governance-completeness"), "the base must carry no status treatment").toEqual(new Set());
    const states = [".governance-completeness.complete", ".governance-completeness.partial", ".governance-completeness.unknown"];
    const seen = states.map((selector) => {
      const family = families(selector);
      expect(family.size, `${selector} styles no status family`).toBeGreaterThan(0);
      return [...family].sort().join("+");
    });
    expect(new Set(seen).size, `three states share a treatment: ${seen.join(" | ")}`).toBe(3);
  });

  it("does not express a disabled control through opacity", () => {
    const styles = read("./styles.css") + read("./pages/ProjectAIIntegration.css") + read("./design-system/resource-list.css") + read("./design-system/resource-card.css");
    const offenders: string[] = [];
    for (const rule of styles.matchAll(/([^{}]+)\{([^}]*)\}/g)) {
      const selector = rule[1].trim().split("\n").pop()!.trim();
      if (!/:disabled|\[disabled\]|\[aria-disabled|\.disabled\b|\.unavailable\b/.test(selector)) continue;
      if (!/(?:^|;)\s*opacity\s*:/.test(rule[2])) continue;
      if (opacityDisabledAllowlist.includes(selector)) continue;
      offenders.push(selector);
    }
    expect(offenders, `disabled state carried by opacity: ${offenders.join(" | ")}`).toEqual([]);
  });

  // A link in prose that inherits body colour is discoverable only by hovering,
  // which §8.6 does not allow. Every anchor therefore states what it is: a
  // navigation item, a button-shaped action, the skip link, or .text-link.
  it("gives every anchor a class that says what it is", () => {
    const stylesPath = "./styles.css";
    const sourceRoot = dirname(fileURLToPath(new URL(stylesPath, import.meta.url)));
    const bare: string[] = [];
    const visit = (path: string) => {
      for (const entry of readdirSync(path)) {
        const full = join(path, entry);
        if (statSync(full).isDirectory()) {
          visit(full);
          continue;
        }
        if (!entry.endsWith(".tsx") || entry.includes(".test.")) continue;
        const source = readFileSync(full, "utf8");
        for (const match of source.matchAll(/<a[\s>]/g)) {
          // Walk to the tag's own ">", ignoring any inside a JSX expression:
          // an onClick handler spells `=>` and would end the tag early.
          let depth = 0;
          let end = match.index! + 2;
          while (end < source.length) {
            const character = source[end];
            if (character === "{") depth += 1;
            else if (character === "}") depth -= 1;
            else if (character === ">" && depth === 0) break;
            end += 1;
          }
          const tag = source.slice(match.index!, end);
          if (!tag.includes("className")) bare.push(`${relative(sourceRoot, full)}: ${tag.slice(0, 60)}`);
        }
      }
    };
    visit(sourceRoot);
    expect(bare, `anchors with no class:\n${bare.join("\n")}`).toEqual([]);
  });

  it("declares no literal font weights in business CSS", () => {
    const styles = read("./styles.css");
    const literal = [
      ...Array.from(styles.matchAll(/font-weight\s*:\s*(\d+)/g), (match) => match[1]),
      // The `font` shorthand puts the weight first, before the size.
      ...Array.from(styles.matchAll(/\bfont\s*:\s*(\d{3})\b/g), (match) => match[1]),
    ];
    expect(literal, `literal font weights: ${literal.join(", ")}`).toEqual([]);
  });

  it("keeps literal colors and primitive-token consumption inside the design-system layer", () => {
    const stylesPath = "./styles.css";
    const sourceRoot = dirname(fileURLToPath(new URL(stylesPath, import.meta.url)));
    const offenders: string[] = [];
    const visit = (directory: string) => {
      for (const entry of readdirSync(directory)) {
        const path = join(directory, entry);
        const rel = relative(sourceRoot, path);
        if (rel === "design-system" || rel.startsWith(`design-system${process.platform === "win32" ? "\\" : "/"}`)) continue;
        if (statSync(path).isDirectory()) {
          visit(path);
          continue;
        }
        if (!/\.(css|ts|tsx)$/.test(path)) continue;
        if (/\.test\.(ts|tsx)$/.test(path)) continue;
        const source = readFileSync(path, "utf8");
        if (/#[0-9a-f]{3,8}\b|rgba?\(/i.test(source) || /var\(--p-/i.test(source)) offenders.push(rel);
      }
    };
    visit(sourceRoot);
    expect(offenders).toEqual([]);
  });
});

describe("component styling reaches the markup", () => {
  // A status variant says what a message means. Where it sits is the
  // container's business, because only the container knows its own header
  // padding — .notice.success once carried one panel's 22px inset and, being
  // declared later than every container rule, applied it in all of them. The
  // result was a success box that lined up with nothing.
  it("keeps horizontal insets out of the notice status variants", () => {
    const styles = read("./styles.css");
    // Every rule, not the first one that mentions the variant: the stylesheet
    // has several, and checking only the first passes without ever reading the
    // one that carries the colour.
    let checked = 0;
    for (const rule of styles.matchAll(/([^{}]+)\{([^}]*)\}/g)) {
      const [, selector, body] = rule;
      // A container qualifying the variant (".settings-form .notice.success")
      // is the container deciding layout, which is the arrangement this is
      // protecting. Only an unqualified variant rule is in scope.
      if (!/^\s*\.notice\.(success|error|warning)\s*$/.test(selector)) continue;
      checked++;
      const name = selector.trim();
      expect(body, `${name} sets a horizontal margin`).not.toMatch(/margin-(?:left|right)\s*:/);
      const shorthand = body.match(/(?:^|;)\s*margin\s*:\s*([^;]+)/);
      const values = shorthand ? shorthand[1].trim().split(/\s+/) : [];
      // margin: A            -> all four sides, horizontal included
      // margin: A B          -> B is horizontal
      // margin: A B C[ D]    -> B (and D) are horizontal
      const horizontal = values.length === 1 ? values[0] : values[1];
      expect(
        horizontal === undefined || horizontal === "0" || horizontal === "auto",
        `${name} sets a horizontal margin of ${horizontal} — layout belongs to the container`,
      ).toBe(true);
    }
    expect(checked, "no unqualified .notice status variant rules were found to check").toBe(3);
  });

  it("lets gap-owning stacks separate feedback and form fields without added margins", () => {
    const styles = read("./styles.css");
    const feedback = [...styles.matchAll(/([^{}]+)\{([^}]*)\}/g)].find(([, selector]) =>
      selector.includes(".runtime-editable") && selector.includes(".capability-detection-panel") && selector.includes(") > .notice"),
    );
    expect(feedback, "shared feedback stack rule is missing").toBeDefined();
    expect(feedback![2]).toMatch(/margin-block:\s*0/);
    expect(styles.indexOf(feedback![0])).toBeGreaterThan(styles.indexOf(".notice.error {"));
    expect(ruleBody(styles, ":is(.form-grid, .price-form-grid) > .field")).toMatch(/margin-block:\s*0/);
    expect(ruleBody(styles, ".price-version-form > .price-form-grid")).toMatch(/margin-block-end:\s*var\(--space-4\)/);
    // The authentication entry layout must not inherit the console's defaults.
    expect(ruleBody(styles, ":where(.main, .modal) .notice:where(:not(:first-child))")).toMatch(/margin-block-start:\s*var\(--space-3\)/);
    expect(ruleBody(styles, ":where(.main, .modal) .notice:where(:not(:last-child))")).toMatch(/margin-block-end:\s*var\(--space-3\)/);
  });

  it("keeps diagnostic evidence a native disclosure with a touch-sized summary", () => {
    const styles = read("./styles.css");
    const summary = ruleBody(styles, ".advisor-check-summary");
    expect(summary).toMatch(/display:\s*grid/);
    expect(summary).toMatch(/min-height:\s*var\(--control-touch-block-size\)/);
    expect(ruleBody(styles, ".advisor-check-body")).toMatch(/gap:\s*var\(--space-3\)/);
    expect(ruleBody(styles, ".system-card.diagnostic-details")).toMatch(/padding:\s*0/);
    expect(ruleBody(styles, ".diagnostic-details > p:where(:not(.notice, .write-path-caption, .write-path-meta))")).toMatch(/padding:\s*var\(--space-3\)\s+var\(--space-4\)/);
  });

  // A class name in the markup with no rule anywhere renders at whatever the
  // cascade happens to give it, which is how an introductory sentence ended up
  // outweighing the dialog heading above it.
  //
  // This used to be a count ("may fall, never rise"), which a rename can walk
  // straight through: drop four names and add one and the total falls while a
  // live element is left unstyled. The ledger below is the debt that exists
  // today; a name may leave it, and a name that wants to join it has to be
  // added deliberately.
  const KNOWN_UNSTYLED_CLASSES = [
    "account-footer",
    "anomaly-panel",
    "appearance-preview-",
    "attribution-panel",
    "auth-challenge-form",
    "chart-panel",
    "developer-page",
    "enrollment-form",
    "provider-expand",
    "providers-page",
    "setup-page",
    "technical",
  ];

  it("does not add class names the stylesheets never style", () => {
    const cssFiles = ["./styles.css", "./pages/ProjectAIIntegration.css", "./design-system/index.css", "./design-system/components.css", "./design-system/resource-list.css", "./design-system/resource-card.css", "./design-system/tokens.css"];
    let css = "";
    for (const file of cssFiles) {
      try {
        css += read(file);
      } catch {
        // A stylesheet that does not exist contributes nothing.
      }
    }
    const defined = new Set(Array.from(css.matchAll(/\.([a-zA-Z][\w-]*)/g), (match) => match[1]));

    const used = new Set<string>();
    const visit = (path: string) => {
      for (const entry of readdirSync(path)) {
        const full = join(path, entry);
        if (statSync(full).isDirectory()) {
          visit(full);
          continue;
        }
        if (!entry.endsWith(".tsx") || entry.includes(".test.")) continue;
        const source = readFileSync(full, "utf8");
        for (const match of source.matchAll(/className=(?:"([^"]*)"|\{`([^`]*)`\})/g)) {
          const raw = (match[1] ?? match[2] ?? "").replace(/\$\{[^}]*\}/g, " ");
          for (const name of raw.split(/\s+/)) if (name) used.add(name);
        }
      }
    };
    // Held in a variable on purpose: Vite statically rewrites a literal
    // new URL("./x", import.meta.url) into an asset URL, which is not a file
    // path. The sibling test above resolves its root the same way.
    const stylesPath = "./styles.css";
    visit(dirname(fileURLToPath(new URL(stylesPath, import.meta.url))));

    const unstyled = Array.from(used).filter((name) => !defined.has(name)).sort();
    expect(unstyled).toEqual(KNOWN_UNSTYLED_CLASSES.filter((name) => unstyled.includes(name)));
  });

  // `.resource-fact` centres its content, which is right for a cell on a row and
  // wrong for a cell in a stack: one neighbour wrapping to two lines makes the
  // grid row taller and every shorter fact in it gets centred, so a line of
  // labels stops being a line. jsdom has no layout, so the declaration is the
  // thing to hold.
  it("starts every drawer fact at the top of its row", () => {
    const rule = ruleBody(read("./styles.css"), ".detail-fact");
    expect(rule, ".detail-fact base rule not found").toBeDefined();
    expect(rule).toMatch(/align-content:\s*start/);
  });

  // Extracting the combobox out of the timezone field moved the markup to a
  // shared class and left the label and note rules on the old one. The alias
  // field then rendered an unstyled label — full-size, near-black, no gap —
  // beside every other field's small grey one. Nothing caught it: the class
  // still had a rule (its positioning), just not these, and jsdom has no
  // layout. Same shape as the drawer inset below.
  it("styles the combobox's own label and note, not only its box", () => {
    const styles = read("./styles.css");
    const root = ruleBody(styles, ".combobox-field");
    expect(root, ".combobox-field base rule not found").toBeDefined();
    for (const selector of [".combobox-field > label", ".combobox-field > small"]) {
      const rule = ruleBody(styles, selector);
      expect(rule, `${selector} not found — a combobox needs its own label and note styling`).toBeDefined();
      expect(rule).toMatch(/font-size:/);
    }
    // And the markup still asks for the class these hang off.
    expect(read("./components.tsx")).toMatch(/combobox-field/);
  });

  // Renaming the drawer's content wrapper left this rule pointing at the old
  // name, and the whole panel lost its inset: headings and facts ran into the
  // left edge while the header above them kept its own padding. Nothing else
  // catches it — the wrapper still had a rule (its grid), just not this one,
  // and jsdom has no layout to measure.
  it("insets the drawer body the way the drawer header is inset", () => {
    const styles = read("./styles.css");
    const bodies = [...styles.matchAll(/\.modal\.drawer > \.([a-z-]+) \{([^}]*)\}/g)];
    const inset = bodies.find(([, , body]) => /padding:/.test(body));
    expect(inset, ".modal.drawer > .<wrapper> rule with a padding not found").toBeDefined();
    const wrapper = inset![1];
    const markup = read("./pages/DeploymentsPage.tsx");
    expect(markup, `.modal.drawer > .${wrapper} styles a wrapper the drawer no longer renders`)
      .toContain(`className="${wrapper}"`);
  });

  // The deployment cards shipped with an action bar held on a single line
  // (flex-wrap: nowrap) whose min-content width was larger than the card track.
  // The card was a grid then, so its single column grew to the bar and took the
  // head, the target and the fact strip with it, out past the card's own border
  // and under the tile beside it. Two declarations keep that from happening
  // again — every child is capped at the card's width, and nothing inside a card
  // refuses to wrap.
  it("caps a resource card's children at the card's own width", () => {
    const css = read("./design-system/resource-card.css");
    expect(css, "the rule capping card children was removed").toMatch(/^\.resource-card > \* \{[^}]*min-width:\s*0/m);
    const rule = ruleBody(css, ".resource-card");
    expect(rule, ".resource-card base rule not found").toBeDefined();
    expect(rule).toMatch(/min-width:\s*0/);
  });

  // A row of tiles ends on one line only if every tile in it is the height of
  // the tallest, and the action bars line up only if the card can be taller than
  // its content and still pin them to the bottom.
  it("gives every card in a row the same height and its actions the bottom edge", () => {
    const css = read("./design-system/resource-card.css");
    const grid = ruleBody(css, ".resource-card-grid");
    expect(grid, ".resource-card-grid base rule not found").toBeDefined();
    expect(grid).not.toMatch(/align-items:\s*(start|flex-start|baseline)/);
    const actions = ruleBody(css, ".resource-card-actions");
    expect(actions, ".resource-card-actions base rule not found").toBeDefined();
    // `align-self`, not `margin-top: auto`: the auto margin pushed every later
    // sibling down with it, so a card that rendered anything after the bar took
    // the bar off the line its neighbours sat on.
    expect(actions).toMatch(/align-self:\s*end/);
    expect(actions).not.toMatch(/margin-top:\s*auto/);
  });

  it("lets every card action bar wrap inside its card", () => {
    const styles = read("./styles.css");
    let checked = 0;
    for (const rule of styles.matchAll(/([^{}]+)\{([^}]*)\}/g)) {
      const [, selector, body] = rule;
      if (!/deployment-compact-actions/.test(selector)) continue;
      checked++;
      expect(body, `${selector.trim()} stops the card action bar wrapping`).not.toMatch(/flex-wrap:\s*nowrap/);
      // Scrolling the bar sideways hides controls behind a gesture no pointer
      // announces; inside a card there is room to wrap instead.
      expect(body, `${selector.trim()} scrolls the card action bar sideways`).not.toMatch(/overflow(-x)?:\s*auto/);
    }
    expect(checked, "no .deployment-compact-actions rules were found to check").toBeGreaterThan(0);
  });

  // A table cell told to lay out as flex stops being a table cell: the browser
  // drops its colSpan and sizes it to the first column. The band's flex run
  // therefore belongs to a wrapper inside the cell, and no rendering test can
  // see this — styles.css is never loaded by jsdom.
  it("keeps the route alias band's flex run off the table cell", () => {
    const css = read("./styles.css");
    expect(ruleBody(css, ".route-group-band"), ".route-group-band rule not found").toMatch(/display:\s*flex/);
    expect(ruleBody(css, ".route-group-heading th"), ".route-group-heading th rule not found").not.toMatch(/display:\s*(flex|grid)/);
  });

  // In fixed layout the unsized column gets only what the sized ones leave. The
  // three widths summed to the table's own min-width once, which left the
  // target column — the one the row is about — exactly zero pixels.
  it("leaves the route table's target column room to exist", () => {
    const css = read("./styles.css");
    const rem = (selector: string, property: string) => {
      const body = ruleBody(css, selector);
      expect(body, `${selector} rule not found`).toBeDefined();
      const value = body!.match(new RegExp(`${property}:\\s*([0-9.]+)rem`))?.[1];
      expect(value, `${selector} declares no ${property} in rem`).toBeDefined();
      return Number(value);
    };
    const floor = rem(".route-table", "min-width");
    const sized = rem(".route-col-priority", "width") + rem(".route-col-status", "width") + rem(".route-col-actions", "width");
    expect(floor - sized, "the sized columns leave the target column less than 10rem").toBeGreaterThanOrEqual(10);
  });

  // `.usage-table td` is (0,1,1) and sets colour, size and white-space, so a
  // bare class on the same cell loses every declaration it exists for.
  it("qualifies the failed-request timestamp cell against the table's own td rule", () => {
    const css = read("./styles.css");
    expect(ruleBody(css, ".usage-failure-time"), "an unqualified .usage-failure-time rule is inert").toBeUndefined();
    expect(ruleBody(css, ".usage-table td.usage-failure-time")).toMatch(/white-space:\s*nowrap/);
  });

  // The trigger of a destructive action is drawn like its neighbours and states
  // what it is on hover and on focus — a keyboard operator never hovers. The
  // class name is in components.tsx, so a rename in one file alone leaves the
  // button with no danger affordance at all and every test still green.
  it("keeps a danger treatment on the quiet destructive trigger", () => {
    const css = read("./styles.css");
    const rule = css.match(/^\.button\.quiet-danger:hover:not\(:disabled\)[^{]*\{([^}]*)\}/m)?.[1];
    expect(rule, ".button.quiet-danger hover/focus rule not found").toBeDefined();
    expect(rule).toMatch(/--color-status-danger/);
    expect(css).toMatch(/\.button\.quiet-danger:focus-visible/);
    expect(read("./components.tsx")).toMatch(/className = "button ghost quiet-danger"/);
  });

  // A length flex-basis binds to the parent's main axis, so one declaration is a
  // width inside a row and a height inside a column. This control is used in
  // both: a row of buttons on the provider and deployment lists, and
  // .inline-test-cell — a column — in the route table. A 196px basis was read as
  // a height there and stretched every route row from 77px to 229px. The width
  // is declared outright, so the basis has to stay axis-neutral.
  it("keeps the inline test control's flex basis axis-neutral", () => {
    const rule = ruleBody(read("./styles.css"), ".inline-test-control");
    expect(rule, ".inline-test-control base rule not found").toBeDefined();
    expect(rule).toMatch(/width:\s*196px/);
    expect(rule).toMatch(/flex:\s*0\s+0\s+auto/);
  });
});
