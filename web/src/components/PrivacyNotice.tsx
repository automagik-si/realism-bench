import { useEffect, useRef, useState } from "react";

const PRIVACY_NOTICE_KEY = "automagik_privacy_notice_v1";
export const PRIVACY_POLICY_URL = "https://automagik.si/privacy/";

function readDismissed(): boolean {
  try {
    return window.localStorage.getItem(PRIVACY_NOTICE_KEY) === "1";
  } catch {
    return false;
  }
}

/**
 * Explains cookies, anonymous votes and AI labels once. low keeps it at the bottom edge of the window,
 * where it stands after everything else on the page.
 */
export function PrivacyNotice({ low = false }: { low?: boolean }) {
  const [dismissed, setDismissed] = useState(readDismissed);
  const [open, setOpen] = useState(false); // phones show one line of the text until then
  const notice = useRef<HTMLElement>(null);
  useEffect(() => {
    const el = notice.current;
    if (!low || !el) return;
    // What the keyboard reaches is scrolled to above the notice, never under it.
    const root = document.documentElement.style;
    const sized = new ResizeObserver(() => (root.scrollPaddingBottom = `${el.offsetHeight + 12}px`));
    sized.observe(el);
    return () => {
      sized.disconnect();
      root.scrollPaddingBottom = "";
    };
  }, [low, dismissed]);
  if (dismissed) return null;

  function dismiss() {
    setDismissed(true);
    try {
      window.localStorage.setItem(PRIVACY_NOTICE_KEY, "1");
    } catch {
      // Without storage the notice stays away for this visit only.
    }
  }

  return (
    <aside ref={notice} className={`privacy${open ? " open" : ""}${low ? " low" : ""}`} aria-label="Privacy and AI notice">
      <p id="privacy-text">
        <strong>No tracking cookies.</strong> Only an essential sign-in cookie when you vote with Automagik ID. Public votes use anonymous
        hashes, and AI outputs are labeled.{" "}
        <a href={PRIVACY_POLICY_URL} target="_blank" rel="noopener noreferrer">
          Privacy policy
        </a>
      </p>
      <button type="button" className="privacy-more" aria-expanded={open} aria-controls="privacy-text" onClick={() => setOpen((o) => !o)}>
        {open ? "Less" : "More"}
      </button>
      <button type="button" onClick={dismiss}>
        Got it
      </button>
    </aside>
  );
}
