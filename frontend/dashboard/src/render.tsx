import React, {
  Suspense,
  createContext,
  lazy,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import { NativeSelect } from "@/components/ui/native-select";
import { Badge } from "@/components/ui/badge";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { Tabs, TabsList, TabsTrigger, TabsContent } from "@/components/ui/tabs";
import { Copy, LoaderCircle } from "lucide-react";
import { cn } from "@/lib/utils";
import { statusLabel, statusTone } from "./pill";
import { polishNodes } from "./polish";
import { RevenueSection } from "./revenue-section";
import { parseSpec } from "./theme-spec";
import { SavedFiltersBar } from "./saved-filters-bar";
import { isRecordPath } from "./peek";
import { recordSplit, SectionTabs } from "./section-tabs";
import { attributes, textOf, withCellLabels, type ViewNode } from "./adapter";
import { useRuntime, WorkspaceLink } from "./runtime";

const ThemePreview = lazy(() => import("./theme-preview"));
const ThemeEditor = lazy(() => import("./theme-editor"));

// Filter results replace the server-rendered form. Remember that an automatic
// search initiated the navigation so the replacement input can retain the
// user's keyboard focus and caret instead of interrupting their typing.
let pendingAutoSearchFocus: { action: string; restore: boolean } | null = null;

// The theme form is plain and complete on its own. This keeps its DOM in place
// (so nothing typed is lost when the editor chunk arrives) and adds the live
// preview and contrast table beside it once the chunk has loaded.
function ThemeEditorHost({
  overrides,
  children,
}: {
  overrides?: string;
  children: ReactNode;
}) {
  const [root, setRoot] = useState<HTMLElement | null>(null);
  return (
    <>
      <div className="theme-editor" ref={setRoot}>
        {children}
      </div>
      {root && (
        <Suspense fallback={null}>
          <ThemeEditor root={root} overrides={overrides} />
        </Suspense>
      )}
    </>
  );
}
// <code> values inside table cells and definition lists get a copy button.
const CellContext = createContext(false);
function CopyCode({ node }: { node: ViewNode }) {
  const { copy } = useRuntime();
  const value = textOf(node);
  return (
    <span className="copy-code">
      <code {...attributes(node)}>{value}</code>
      <button
        type="button"
        className="copy-button"
        aria-label={`Copy ${value}`}
        onClick={() => void copy(value)}
      >
        <Copy size={12} />
      </button>
    </span>
  );
}
const hasLinkRow = (n: ViewNode): boolean =>
  n.tag === "tr"
    ? n.children.some(function find(c: ViewNode): boolean {
        return c.tag === "a" || c.children.some(find);
      })
    : n.children.some(hasLinkRow);
const firstHref = (n: ViewNode): string | undefined => {
  if (n.tag === "a") return n.attrs.href;
  for (const c of n.children) {
    const href = firstHref(c);
    if (href) return href;
  }
};
// Keys that survive a refresh: an element keeps its id, a table row the record
// it links to (so a new row on top does not turn every row into another
// record), and anything else its place among its own kind.
function childKeys(nodes: ViewNode[]): string[] {
  const count = new Map<string, number>();
  return nodes.map((node) => {
    const name =
      node.attrs.id || (node.tag === "tr" && firstHref(node)) || node.tag;
    const n = count.get(name) ?? 0;
    count.set(name, n + 1);
    return `${name} ${n}`;
  });
}
const renderChildren = (nodes: ViewNode[]) => {
  const keys = childKeys(nodes);
  return nodes.map((node, i) => <RenderNode key={keys[i]} node={node} />);
};
// filterFields counts the fields a person fills in: selects and inputs, not
// hidden ones or buttons.
function filterFields(n: ViewNode): number {
  const own =
    n.tag === "select" ||
    (n.tag === "input" &&
      !["hidden", "submit", "button", "reset"].includes(
        (n.attrs.type ?? "text").toLowerCase(),
      ))
      ? 1
      : 0;
  return n.children.reduce((sum, c) => sum + filterFields(c), own);
}
// React puts a refreshed defaultValue on the element, but the browser goes on
// showing the first one.
function showDefaults(form: HTMLFormElement) {
  for (const el of form.elements) {
    if (el instanceof HTMLTextAreaElement) {
      if (el.value !== el.defaultValue) el.value = el.defaultValue;
    } else if (el instanceof HTMLInputElement) {
      if (el.type === "checkbox" || el.type === "radio") {
        if (el.checked !== el.defaultChecked) el.checked = el.defaultChecked;
      } else if (el.type !== "file" && el.value !== el.defaultValue)
        el.value = el.defaultValue;
    }
  }
}
function Form({ node }: { node: ViewNode }) {
  const { submit, pending, markDirty } = useRuntime();
  const form = useRef<HTMLFormElement>(null);
  const baseline = useRef<string | null>(null);
  const searchTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const [dirty, setDirty] = useState(false);
  const fingerprint = (el: HTMLFormElement) =>
    JSON.stringify(
      [...new FormData(el)].map(([key, value]) => [
        key,
        typeof value === "string"
          ? value
          : [value.name, value.size, value.lastModified],
      ]),
    );
  useEffect(() => {
    const el = form.current;
    return () => {
      if (searchTimer.current) clearTimeout(searchTimer.current);
      if (el) markDirty(el, false);
    };
  }, [markDirty]);
  // A refresh may bring new values into an untouched form; they are what an
  // edit is compared with from then on.
  useEffect(() => {
    if (!form.current || dirty) return;
    showDefaults(form.current);
    baseline.current = fingerprint(form.current);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [node]);
  const filterForm =
    (node.attrs.class ?? "").split(/\s+/).includes("filters") &&
    (node.attrs.method ?? "get").toLowerCase() === "get";
  const autoSearch = filterForm && node.attrs["data-auto-search"] === "true";
  // On a phone a filter form folds away behind a "Filters" button, all but
  // its search.
  const [filtersOpen, setFiltersOpen] = useState(false);
  const foldable = filterForm && filterFields(node) >= 2;
  useEffect(() => {
    const el = form.current;
    if (!autoSearch || !el || pendingAutoSearchFocus?.action !== el.action)
      return;
    const restore = pendingAutoSearchFocus.restore;
    pendingAutoSearchFocus = null;
    if (!restore) return;
    const input = el.querySelector<HTMLInputElement>(
      'input[type="search"][name="q"]',
    );
    if (!input) return;
    input.focus({ preventScroll: true });
    input.setSelectionRange(input.value.length, input.value.length);
  }, [autoSearch, node]);
  return (
    <form
      {...attributes(node)}
      ref={(el) => {
        form.current = el;
        if (el && baseline.current === null) baseline.current = fingerprint(el);
      }}
      aria-busy={pending}
      data-dirty={dirty || undefined}
      data-folded={(foldable && !filtersOpen) || undefined}
      onBlurCapture={(event) => {
        if (
          pendingAutoSearchFocus?.action === event.currentTarget.action &&
          event.target instanceof HTMLInputElement &&
          event.target.type === "search" &&
          event.relatedTarget
        ) {
          pendingAutoSearchFocus.restore = false;
        }
      }}
      onInput={(event) => {
        const changed = fingerprint(event.currentTarget) !== baseline.current;
        setDirty(changed);
        markDirty(event.currentTarget, changed);
        const target = event.target;
        if (
          autoSearch &&
          target instanceof HTMLInputElement &&
          target.type === "search" &&
          target.name === "q"
        ) {
          if (searchTimer.current) clearTimeout(searchTimer.current);
          searchTimer.current = setTimeout(() => {
            searchTimer.current = null;
            const current = form.current;
            if (
              current &&
              !current.closest<HTMLElement>(".react-content")?.hidden
            ) {
              const search = current.querySelector<HTMLInputElement>(
                'input[type="search"][name="q"]',
              );
              pendingAutoSearchFocus = {
                action: current.action,
                restore:
                  document.activeElement === search ||
                  document.activeElement === document.body,
              };
              submit(current, null);
            }
          }, 250);
        }
      }}
      onSubmit={(event) => {
        event.preventDefault();
        submit(
          event.currentTarget,
          (event.nativeEvent as SubmitEvent)
            .submitter as HTMLButtonElement | null,
        );
      }}
    >
      {foldable && (
        <button
          type="button"
          className="filters-toggle"
          aria-expanded={filtersOpen}
          onClick={() => setFiltersOpen((open) => !open)}
        >
          Filters
        </button>
      )}
      {renderChildren(node.children)}
      {dirty && node.attrs.class?.includes("setting-form") && (
        <small className="unsaved-note">Unsaved change</small>
      )}
      {filterForm && <SavedFiltersBar form={form} />}
    </form>
  );
}
function PolicyTable({ node }: { node: ViewNode }) {
  const runtime = useRuntime();
  const groups = [
    ...new Set(
      node.children
        .flatMap((section) => section.children)
        .map((row) => row.attrs["data-setting-group"])
        .filter(Boolean),
    ),
  ];
  const initial = (runtime.page.focusSetting || location.hash).includes(
    "setting-",
  )
    ? node.children
        .flatMap((s) => s.children)
        .find(
          (r) =>
            r.attrs.id ===
            (runtime.page.focusSetting || location.hash.slice(1)),
        )?.attrs["data-setting-group"]
    : undefined;
  const [group, setGroup] = useState(initial || groups[0]);
  return (
    <div className="policy-browser">
      <Tabs value={group} onValueChange={setGroup}>
        <TabsList aria-label="Policy categories" className="policy-tabs">
          {groups.map((value) => (
            <TabsTrigger value={value} key={value}>
              {value}
            </TabsTrigger>
          ))}
        </TabsList>
        {groups.map((value) => (
          <TabsContent
            key={value}
            value={value}
            forceMount
            className={value === group ? "" : "hidden"}
          >
            <Table {...attributes(node)} className="settings policy-table">
              <TableHeader>
                {node.children
                  .filter((n) => n.tag === "thead")
                  .flatMap((n) => renderChildren(n.children))}
              </TableHeader>
              <TableBody>
                {node.children
                  .filter((n) => n.tag === "tbody")
                  .flatMap((n) =>
                    renderChildren(
                      n.children.filter(
                        (row) =>
                          !row.attrs["data-setting-group"] ||
                          row.attrs["data-setting-group"] === value,
                      ),
                    ),
                  )}
              </TableBody>
            </Table>
          </TabsContent>
        ))}
      </Tabs>
    </div>
  );
}
export function RenderNode({ node: n }: { node: ViewNode }): ReactNode {
  const runtime = useRuntime();
  const inCell = useContext(CellContext);
  const props = attributes(n);
  const cls = n.attrs.class || "";
  const children = () => renderChildren(n.children);
  if (n.tag === "#text") return n.text;
  if (n.tag === "form") return <Form node={n} />;
  if (n.tag === "a")
    return (
      <WorkspaceLink {...props} href={n.attrs.href}>
        {children()}
      </WorkspaceLink>
    );
  if (n.tag === "input") {
    const type = n.attrs.type || "text";
    if (type === "checkbox" || type === "radio")
      return (
        <Input
          {...props}
          type={type}
          defaultChecked={"checked" in n.attrs}
          defaultValue={n.attrs.value || "on"}
        />
      );
    const input = (
      <Input
        {...props}
        defaultValue={type === "file" ? undefined : n.attrs.value}
      />
    );
    return n.attrs["data-date-label"] ? (
      <label className="filter-date-field">
        <span>{n.attrs["data-date-label"]}</span>
        {input}
      </label>
    ) : (
      input
    );
  }
  if (n.tag === "textarea")
    return <Textarea {...props} defaultValue={textOf(n)} />;
  if (n.tag === "select") {
    const selected = n.children
      .filter((n) => n.tag === "option" && "selected" in n.attrs)
      .map((n) => n.attrs.value ?? textOf(n));
    const initial =
      n.attrs.multiple !== undefined
        ? selected
        : (selected[0] ??
          n.children.find((n) => n.tag === "option")?.attrs.value);
    return (
      <NativeSelect
        // React ignores a changed defaultValue on a select, unlike on inputs.
        key={JSON.stringify(initial)}
        {...props}
        defaultValue={initial}
      >
        {children()}
      </NativeSelect>
    );
  }
  if (n.tag === "option")
    return (
      <option {...props} value={n.attrs.value}>
        {children()}
      </option>
    );
  // A status pill that happens to open a modal, not a dashboard action button.
  if (n.tag === "button" && cls.includes("risk-score"))
    return <button {...props}>{children()}</button>;
  if (n.tag === "button")
    return (
      <Button
        {...props}
        value={n.attrs.value}
        disabled={runtime.pending || "disabled" in n.attrs}
        variant={
          cls.includes("linkbtn")
            ? "ghost"
            : /\bbtn\b/.test(cls) && /\bdanger\b/.test(cls)
              ? "destructive"
              : /\bbtn\b/.test(cls) && /\bsecondary\b/.test(cls)
                ? "outline"
                : cls.includes("btn")
                  ? "default"
                  : "outline"
        }
        onClick={
          n.attrs["data-copy"]
            ? () => {
                const value = n.attrs["data-copy"];
                runtime.copy(
                  (document.getElementById(value) as HTMLInputElement | null)
                    ?.value || value,
                );
              }
            : undefined
        }
      >
        {n.attrs["data-copy"] && <Copy size={14} />} {children()}
      </Button>
    );
  if (n.tag === "span" && /\b(status|mode|flag|badge)\b/.test(cls)) {
    const text = textOf(n);
    // A plain status word reads as a label ("Requires action") with a dot in
    // its tone; richer content (links, counts) renders as given.
    const plain = n.children.every((c) => c.tag === "#text");
    return (
      <Badge
        {...props}
        variant="secondary"
        className={cn(cls, "pill", `pill-${statusTone(text)}`)}
      >
        {plain ? (
          <>
            <span className="pill-dot" aria-hidden="true" />
            {statusLabel(text)}
          </>
        ) : (
          children()
        )}
      </Badge>
    );
  }
  if (n.tag === "table")
    return cls.includes("settings") ? (
      <PolicyTable node={n} />
    ) : (
      <Table
        {...props}
        data-nav={hasLinkRow(n) || undefined}
        className="operational-table"
      >
        {renderChildren(withCellLabels(n).children)}
      </Table>
    );
  if ("data-theme-editor" in n.attrs)
    // The form is plain and complete; the editor adds live preview and contrast.
    return (
      <ThemeEditorHost overrides={n.attrs["data-overrides"]}>
        {children()}
      </ThemeEditorHost>
    );
  if ("data-theme-preview" in n.attrs) {
    // The card's colours are drawn from the seeds it carries; without JS (or
    // with a broken spec) the card is just its name and badges.
    const spec = parseSpec(n.attrs["data-theme-spec"]);
    return spec ? (
      <Suspense fallback={<div className="theme-preview-pending" />}>
        <ThemePreview
          spec={spec}
          name={n.attrs["data-theme-name"] ?? "theme"}
        />
      </Suspense>
    ) : null;
  }
  if (n.tag === "section" && n.attrs.id === "revenue")
    return (
      <section {...props}>
        <RevenueSection
          node={n}
          render={(c, i) => (
            <RenderNode key={c.attrs.id || `${c.tag}-${i}`} node={c} />
          )}
        />
      </section>
    );
  if (n.tag === "thead")
    return <TableHeader {...props}>{children()}</TableHeader>;
  if (n.tag === "tbody") return <TableBody {...props}>{children()}</TableBody>;
  if (n.tag === "tr") return <TableRow {...props}>{children()}</TableRow>;
  if (n.tag === "th") return <TableHead {...props}>{children()}</TableHead>;
  if (n.tag === "td")
    return (
      <CellContext.Provider value>
        <TableCell {...props}>{children()}</TableCell>
      </CellContext.Provider>
    );
  if (n.tag === "dd")
    return (
      <CellContext.Provider value>
        <dd {...props}>{children()}</dd>
      </CellContext.Provider>
    );
  if (n.tag === "code" && inCell) return <CopyCode node={n} />;
  if (n.tag === "details")
    return (
      <details
        {...props}
        open={
          n.children.some((n) => n.attrs.class?.includes("route-result")) ||
          "open" in n.attrs ||
          undefined
        }
      >
        {children()}
      </details>
    );
  if (["script", "style", "iframe", "object", "embed"].includes(n.tag))
    return null;
  if (n.tag === "img") return <img {...props} alt={n.attrs.alt || ""} />;
  if (n.tag === "br" || n.tag === "hr")
    return React.createElement(n.tag, props);
  return React.createElement(n.tag, props, children());
}
export function PageContent({
  nodes,
  href,
  syncHash,
}: {
  nodes: ViewNode[];
  /** The page's own URL; record pages get inner section tabs. */
  href?: string;
  /** Keep the selected inner tab in the URL hash (the active workspace tab). */
  syncHash?: boolean;
}) {
  // Readable money, dates, status pills and empty states (presentation only).
  const shown = useMemo(() => polishNodes(nodes), [nodes]);
  const split = href && isRecordPath(href) ? recordSplit(shown) : null;
  if (split)
    return (
      <SectionTabs split={split} render={renderChildren} syncHash={syncHash} />
    );
  return <>{renderChildren(shown)}</>;
}
