import { useState } from "react";

export const PRIVACY_NOTICE_KEY = "automagik_privacy_notice_v1";
export const PRIVACY_POLICY_URL = "https://automagik.si/privacy/";

function readDismissed(): boolean {
  try {
    return window.localStorage.getItem(PRIVACY_NOTICE_KEY) === "1";
  } catch {
    return false;
  }
}

// PrivacyToast is a discreet bottom-right notice (no overlay, no backdrop)
// that explains cookies, anonymous vote hashes and AI labeling once.
export function PrivacyToast({ hidden }: { hidden: boolean }) {
  const [dismissed, setDismissed] = useState<boolean>(() => readDismissed());

  if (dismissed || hidden) return null;

  function dismiss() {
    setDismissed(true);
    try {
      window.localStorage.setItem(PRIVACY_NOTICE_KEY, "1");
    } catch {
      // storage unavailable: the notice stays dismissed for this page view
    }
  }

  return (
    <aside className="p-toast" id="privacy-toast" role="status" aria-label="Privacy and AI notice">
      <div className="p-toast-head">
        <svg
          className="p-toast-icon"
          width="13"
          height="13"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          strokeWidth="2"
          strokeLinecap="round"
          strokeLinejoin="round"
          aria-hidden="true"
        >
          <path d="M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z" />
        </svg>
        <span className="p-toast-title">Privacy &amp; AI</span>
        <button type="button" className="p-toast-x" aria-label="Dismiss notice" onClick={dismiss}>
          ×
        </button>
      </div>
      <p className="p-toast-body">
        No tracking cookies — only an essential sign-in cookie when you vote with Automagik ID. Public votes use
        anonymous hashes, and AI outputs are labeled.
      </p>
      <div className="p-toast-foot">
        <a className="p-toast-link" href={PRIVACY_POLICY_URL} target="_blank" rel="noopener noreferrer">
          Privacy policy
        </a>
        <button type="button" className="p-toast-ok" onClick={dismiss}>
          Got it
        </button>
      </div>
    </aside>
  );
}
