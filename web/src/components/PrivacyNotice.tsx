import { useState } from "react";

const PRIVACY_NOTICE_KEY = "automagik_privacy_notice_v1";
export const PRIVACY_POLICY_URL = "https://automagik.si/privacy/";

function readDismissed(): boolean {
  try {
    return window.localStorage.getItem(PRIVACY_NOTICE_KEY) === "1";
  } catch {
    return false;
  }
}

/** Explains cookies, anonymous votes and AI labels once. It takes its own space and covers nothing. */
export function PrivacyNotice() {
  const [dismissed, setDismissed] = useState(readDismissed);
  const [open, setOpen] = useState(false); // phones show one line of the text until then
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
    <aside className={open ? "privacy open" : "privacy"} aria-label="Privacy and AI notice">
      <p id="privacy-text">
        No tracking cookies — only an essential sign-in cookie when you vote with Automagik ID. Public votes use anonymous hashes, and AI
        outputs are labeled.{" "}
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
