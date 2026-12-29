// Follows a crypto payment without reloading: asks for the page again every
// 10 seconds and replaces its content only when the payment's state changed,
// so a copied address or a coin being chosen is left alone.
(() => {
  const state = () => document.querySelector("[data-crypto-state]");
  async function tick() {
    try {
      const r = await fetch(location.href, { credentials: "same-origin", cache: "no-store", redirect: "manual" });
      if (r.type === "opaqueredirect") {
        // Paid: the server sends the buyer on to the merchant.
        location.reload();
        return;
      }
      if (r.ok) {
        const next = new DOMParser().parseFromString(await r.text(), "text/html");
        const now = next.querySelector("[data-crypto-state]");
        if (now?.dataset.cryptoState !== state().dataset.cryptoState)
          document.querySelector("main").replaceWith(document.adoptNode(next.querySelector("main")));
      }
    } catch (e) {
      // Offline for a moment: ask again.
    }
    if (state()) setTimeout(tick, 10000);
  }
  if (state()) setTimeout(tick, 10000);
})();
