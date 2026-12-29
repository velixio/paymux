import React, {
  createContext,
  useContext,
  useCallback,
  useEffect,
  useState,
  type ReactNode,
} from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useRouter, Link, useBlocker } from "@tanstack/react-router";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Button } from "@/components/ui/button";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { LoaderCircle } from "lucide-react";
import { useOptionalTabs } from "./tabs-context";
import { guardPeek, isWide, peekClickTarget, peekOf } from "./peek";
import { leavesSection } from "./tabs";
import {
  parseDashboard,
  parseServerHTML,
  isDownloadPath,
  preservePostedValues,
  type DashboardPage,
} from "./adapter";
let revisions = 0;
export const queryKey = (href: string) => ["dashboard", href];
type Submission = {
  form: HTMLFormElement;
  button: HTMLButtonElement | null;
  data: FormData;
  action: string;
  method: string;
  label: string;
};
type Runtime = {
  page: DashboardPage;
  submit: (form: HTMLFormElement, button: HTMLButtonElement | null) => void;
  pending: boolean;
  markDirty: (form: HTMLFormElement, dirty: boolean) => void;
  hasEdits: boolean;
  copy: (value: string) => Promise<void>;
};
const Context = createContext<Runtime | null>(null);
export function useRuntime() {
  const value = useContext(Context);
  if (!value) throw Error("Missing workspace runtime");
  return value;
}
export function WorkspaceLink({
  href = "",
  children,
  ...props
}: React.AnchorHTMLAttributes<HTMLAnchorElement>) {
  const tabs = useOptionalTabs();
  const router = useRouter({ warn: false });
  const url = new URL(href, location.href);
  return !props.target &&
    !props.download &&
    !isDownloadPath(url.pathname) &&
    url.origin === location.origin &&
    (/^\/dashboard(?:\/|$)/.test(url.pathname) || url.pathname === "/setup") ? (
    <Link
      to={url.pathname}
      search={Object.fromEntries(url.searchParams)}
      hash={url.hash.slice(1)}
      activeOptions={{ exact: true }}
      {...props}
      onClick={(event) => {
        // Alt-click opens a new tab. A plain click navigates in the current
        // tab (the shell replaces it, or opens a new tab when it is pinned);
        // Ctrl/Meta/Shift/middle clicks stay with the browser.
        if (
          tabs &&
          event.altKey &&
          !event.ctrlKey &&
          !event.metaKey &&
          !event.shiftKey &&
          event.button === 0
        ) {
          event.preventDefault();
          tabs.openHref(url.pathname + url.search, "new");
          return;
        }
        // On a list page (desktop), a plain click on a record link in a table
        // row opens the record in the side pane instead of leaving the list.
        const here = router.state.location;
        const peekTo =
          tabs &&
          !event.defaultPrevented &&
          !event.altKey &&
          !event.ctrlKey &&
          !event.metaKey &&
          !event.shiftKey &&
          event.button === 0 &&
          isWide() &&
          event.currentTarget.closest("tbody tr") &&
          !event.currentTarget.closest(".peek-pane")
            ? peekClickTarget(
                url.pathname + url.search,
                here.pathname + here.searchStr,
              )
            : null;
        if (peekTo) {
          event.preventDefault();
          const to = new URL(peekTo, location.origin);
          // The first open is a history step (Back closes the pane); moving to
          // another record replaces it.
          const replace = !!peekOf(here.pathname + here.searchStr);
          const navigate = () =>
            void router.navigate({
              to: to.pathname,
              search: Object.fromEntries(to.searchParams),
              replace,
              ignoreBlocker: true,
            });
          if (replace) guardPeek(navigate);
          else navigate();
          return;
        }
        // On a record (its page, or the side pane), a content link to another
        // section opens in a tab of that section instead of replacing the
        // work here. The sidebar and same-section links navigate in place.
        if (
          tabs &&
          !event.defaultPrevented &&
          !event.altKey &&
          !event.ctrlKey &&
          !event.metaKey &&
          !event.shiftKey &&
          event.button === 0 &&
          event.currentTarget.closest(".react-content, .peek-pane") &&
          leavesSection(
            url.pathname + url.search,
            here.pathname + here.searchStr,
            !!event.currentTarget.closest(".peek-pane"),
          )
        ) {
          event.preventDefault();
          tabs.openInSection(url.pathname + url.search);
          return;
        }
        if (["#routing", "#route-test"].includes(url.hash)) {
          const details = document.querySelector<HTMLDetailsElement>(
            ".react-content .routing-disclosure",
          );
          if (details) details.open = true;
        }
        props.onClick?.(event);
      }}
    >
      {children}
    </Link>
  ) : (
    <a href={href} {...props}>
      {children}
    </a>
  );
}
export function RuntimeProvider({
  page,
  children,
  guard = true,
  pinned = false,
  inPane = false,
  onDirtyChange,
}: {
  page: DashboardPage;
  children: ReactNode;
  /**
   * Whether leaving this view asks about unsaved edits. Only the visible,
   * unpinned tab guards: hidden tabs keep their edits, and a pinned tab opens
   * a new tab instead of being replaced.
   */
  guard?: boolean;
  /** A pinned tab opens other pages in a new tab, so only a new query on the
   *  same page can replace (and discard) its edits. */
  pinned?: boolean;
  /** The view is the side pane: a saved form updates the record in place and
   *  the list underneath stays where it is. */
  inPane?: boolean;
  /** Reports whether this view has unsaved edits (false again on unmount). */
  onDirtyChange?: (dirty: boolean) => void;
}) {
  const router = useRouter();
  const client = useQueryClient();
  const [review, setReview] = useState<Submission | null>(null);
  const [notice, setNotice] = useState("");
  const [dirtyForms, setDirtyForms] = useState(new Set<HTMLFormElement>());
  const markDirty = useCallback(
    (form: HTMLFormElement, dirty: boolean) =>
      setDirtyForms((previous) => {
        const next = new Set(previous);
        if (dirty) next.add(form);
        else next.delete(form);
        return next;
      }),
    [],
  );
  const dirty = dirtyForms.size > 0;
  useEffect(() => {
    onDirtyChange?.(dirty);
  }, [dirty, onDirtyChange]);
  useEffect(() => () => onDirtyChange?.(false), [onDirtyChange]);
  const mutation = useMutation({
    mutationFn: async (s: Submission) => {
      const hasFiles = [...s.data.values()].some(
        (v) => v instanceof File && v.size > 0,
      );
      const payload =
        hasFiles || s.form.enctype === "multipart/form-data"
          ? s.data
          : new URLSearchParams(
              [...s.data.entries()].map(([k, v]) => [
                k,
                typeof v === "string" ? v : v.name,
              ]),
            );
      const response = await fetch(s.action, {
        method: s.method,
        body: payload,
        credentials: "same-origin",
        headers: { Accept: "text/html" },
      });
      if (!response.headers.get("content-type")?.includes("text/html")) {
        if (!response.ok)
          throw Error(`Unable to complete this action (${response.status}).`);
        const url = URL.createObjectURL(await response.blob());
        const link = document.createElement("a");
        link.href = url;
        link.download =
          response.headers
            .get("content-disposition")
            ?.match(/filename="?([^";]+)"?/)?.[1] || "paymux-export";
        link.click();
        setTimeout(() => URL.revokeObjectURL(url), 1000);
        return null;
      }
      const doc = parseServerHTML(await response.text());
      if (!doc.getElementById("paymux-server-page")) {
        location.assign(response.url);
        return null;
      }
      const href = response.redirected
        ? new URL(response.url).pathname + new URL(response.url).search
        : page.href;
      const next = parseDashboard(doc, href);
      next.focusSetting = s.form.closest("tr[id^=setting-]")?.id;
      next.revision = ++revisions;
      return response.ok ? next : preservePostedValues(next, s.action, s.data);
    },
    onSuccess: async (next) => {
      if (!next) return;
      if ((next.auth && !page.auth) || next.mode !== page.mode) client.clear();
      await client.invalidateQueries({
        queryKey: ["dashboard"],
        refetchType: "none",
      });
      client.setQueryData(queryKey(next.href), next);
      if (!inPane) {
        const url = new URL(next.href, location.origin);
        await router.navigate({
          to: url.pathname,
          search: Object.fromEntries(url.searchParams),
          ignoreBlocker: true,
        });
      }
      setNotice("");
    },
    onError: () => setNotice(""),
  });
  const blocker = useBlocker({
    shouldBlockFn: ({ current, next }) =>
      !(pinned && current.pathname !== next.pathname) &&
      (current.pathname !== next.pathname ||
        JSON.stringify(current.search) !== JSON.stringify(next.search)) &&
      (dirtyForms.size > 0 || mutation.isPending),
    // The shell arms one beforeunload listener for every tab.
    enableBeforeUnload: false,
    disabled: !guard,
    withResolver: true,
  });
  function submit(form: HTMLFormElement, button: HTMLButtonElement | null) {
    if (mutation.isPending) return;
    const action = new URL(
      button?.getAttribute("formaction") ||
        form.getAttribute("action") ||
        page.href,
      location.origin,
    );
    // Another origin, or a form that must leave the workspace (OAuth consent
    // redirects to the client): the browser submits it as a page.
    if (action.origin !== location.origin || form.hasAttribute("data-native")) {
      if (button?.name) {
        const pressed = document.createElement("input");
        pressed.type = "hidden";
        pressed.name = button.name;
        pressed.value = button.value;
        form.append(pressed);
      }
      form.submit();
      return;
    }
    const data = new FormData(form);
    if (button?.name) data.append(button.name, button.value);
    const method = (
      button?.getAttribute("formmethod") ||
      form.method ||
      "get"
    ).toUpperCase();
    if (method === "GET") {
      action.search = new URLSearchParams(
        [...data.entries()].map(([k, v]) => [
          k,
          typeof v === "string" ? v : v.name,
        ]),
      ).toString();
      router.navigate({
        to: action.pathname,
        search: Object.fromEntries(action.searchParams),
        ignoreBlocker: true,
      });
      return;
    }
    const submission = {
      form,
      button,
      data,
      action: action.href,
      method,
      label: button?.textContent?.trim() || "Save changes",
    };
    const needsReview =
      form.classList.contains("setting-form") ||
      /\/(refund|revoke|rotate|accept|submit|evidence|replay|reissue|disable)$/.test(
        action.pathname,
      ) ||
      /\/settings(?:\/|$)/.test(action.pathname);
    // A test changes no setting, so there is nothing to review.
    const isTest = /\/settings\/(notifications|vpn-check)\/test$/.test(
      action.pathname,
    );
    if (needsReview && !isTest) {
      // A native modal sits in the top layer, over the review step and blocking
      // it. Its form keeps what was typed if the review is cancelled.
      form.closest("dialog")?.close();
      setReview(submission);
    } else mutation.mutate(submission);
  }
  async function copy(value: string) {
    try {
      await navigator.clipboard.writeText(value);
      setNotice("Copied to clipboard.");
      setTimeout(() => setNotice(""), 2000);
    } catch {
      setNotice("Copy unavailable. Select the value and copy it manually.");
    }
  }
  const reviewValue = review?.data.getAll("value").at(-1);
  const reviewAmount = review?.data.get("amount");
  return (
    <Context.Provider
      value={{
        page,
        submit,
        pending: mutation.isPending,
        copy,
        markDirty,
        hasEdits: dirtyForms.size > 0,
      }}
    >
      {mutation.isPending && (
        <div className="workspace-saving" role="status">
          <LoaderCircle size={15} className="refreshing" /> Saving changes…
        </div>
      )}
      <Dialog
        open={blocker.status === "blocked"}
        onOpenChange={(open) => {
          if (!open) blocker.reset?.();
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>
              {mutation.isPending
                ? "An action is in progress"
                : "Discard unsaved changes?"}
            </DialogTitle>
            <DialogDescription>
              {mutation.isPending
                ? "Wait for the current action to finish before leaving this page."
                : "Your changes have not been saved. Stay here to finish editing, or discard them and leave this page."}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => blocker.reset?.()}>
              Keep editing
            </Button>
            {!mutation.isPending && (
              <Button onClick={() => blocker.proceed?.()}>
                Discard and leave
              </Button>
            )}
          </DialogFooter>
        </DialogContent>
      </Dialog>
      {notice && (
        <div className="workspace-toast" role="status">
          {notice}
        </div>
      )}
      {mutation.isError && (
        <Alert variant="destructive" className="mutation-error">
          <AlertTitle>Unable to save</AlertTitle>
          <AlertDescription>
            {mutation.error.message} Your edits are still available. Try again.
          </AlertDescription>
          <Button variant="outline" onClick={() => mutation.reset()}>
            Dismiss
          </Button>
        </Alert>
      )}
      {children}
      <Dialog
        open={!!review}
        onOpenChange={(open) => {
          if (!open) {
            review?.button?.focus();
            setReview(null);
          }
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Review change</DialogTitle>
            <DialogDescription>
              Check the scope and value before applying this change. Financial
              actions use the existing Paymux server permissions and validation.
            </DialogDescription>
          </DialogHeader>
          <dl className="review-summary">
            <dt>Action</dt>
            <dd>{review?.label}</dd>
            <dt>Scope</dt>
            <dd>
              {review?.action.includes("/apps/")
                ? "Selected app"
                : review?.action.includes("/settings")
                  ? "Organization · apps without an override"
                  : "Selected record"}
            </dd>
            {reviewValue !== undefined && (
              <>
                <dt>New value</dt>
                <dd>{String(reviewValue)}</dd>
              </>
            )}
            {review?.action.endsWith("/refund") && (
              <>
                <dt>Refund amount</dt>
                <dd>
                  {String(reviewAmount || "All remaining refundable funds")}
                </dd>
              </>
            )}
            {review?.action.endsWith("/reset") && (
              <>
                <dt>Result</dt>
                <dd>
                  Remove this app override and inherit the organization value.
                </dd>
              </>
            )}
          </dl>
          <DialogFooter>
            <Button
              variant="outline"
              onClick={() => {
                review?.button?.focus();
                setReview(null);
              }}
            >
              Cancel
            </Button>
            <Button
              onClick={() => {
                if (review) {
                  mutation.mutate(review);
                  setReview(null);
                }
              }}
            >
              Confirm change
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </Context.Provider>
  );
}
