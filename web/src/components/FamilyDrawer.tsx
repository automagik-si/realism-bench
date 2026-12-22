import { useEffect } from "react";

interface Props {
  open: boolean;
  onClose: () => void;
}

export function FamilyDrawer({ open, onClose }: Props) {
  useEffect(() => {
    document.documentElement.classList.toggle("is-family-open", open);
    if (!open) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => {
      window.removeEventListener("keydown", onKey);
    };
  }, [open, onClose]);

  useEffect(() => {
    return () => {
      document.documentElement.classList.remove("is-family-open");
    };
  }, []);

  return (
    <>
      <div className="fam-scrim" hidden={!open} onClick={onClose} aria-hidden="true" />
      <nav className="fam" id="family-drawer" aria-label="Automagik Family Menu" hidden={!open}>
        <div className="fam-here-block">
          <a className="fam-item is-here" href="/" onClick={onClose} aria-current="page">
            <span className="fam-words">
              <b>Realism Mark</b>
              <span>Zero-asset 3D video benchmark.</span>
            </span>
            <span className="fam-here">You are here</span>
          </a>
        </div>

        <div className="fam-top">
          <a className="fam-home" href="https://automagik.si/" aria-label="Automagik home">
            <span className="fam-lockup">
              <img
                loading="lazy"
                className="fam-lock-cream"
                src="/assets/family/automagik-lockup-three-colours-cream-64.png"
                alt="Automagik"
                height={30}
              />
              <img
                loading="lazy"
                className="fam-lock-ink"
                src="/assets/family/automagik-lockup-three-colours-ink-64.png"
                alt="Automagik"
                height={30}
              />
            </span>
          </a>
          <div className="fam-apps">
            <a className="fam-chip" href="https://automagik.si/desktop/">Desktop</a>
            <a className="fam-chip" href="https://automagik.si/mobile/">Mobile</a>
          </div>
        </div>

        <div className="fam-eyebrow">Open Intelligence</div>
        <ul className="fam-list">
          <li>
            <a className="fam-item" href="https://weunfold.ai/initiatives/alexandria/" target="_blank" rel="noreferrer">
              <span className="fam-words">
                <b>Alexandria</b>
                <span>Open Tokens · Open Intelligence</span>
              </span>
            </a>
          </li>
          <li>
            <a className="fam-item" href="https://weunfold.ai/" target="_blank" rel="noreferrer">
              <span className="fam-words">
                <b>we unfold</b>
                <span>Open Intelligence: a future more people can understand, question, and shape.</span>
              </span>
            </a>
          </li>
        </ul>

        <div className="fam-eyebrow">Products</div>
        <ul className="fam-list">
          <li>
            <a className="fam-item" href="https://automagik.si/omni/">
              <span className="fam-words">
                <span className="fam-word">
                  <img loading="lazy" className="fam-lock-cream" src="/assets/family/omni-wordmark-cream.svg" alt="Omni" height={24} />
                  <img loading="lazy" className="fam-lock-ink" src="/assets/family/omni-wordmark-ink.svg" alt="Omni" height={24} />
                </span>
                <span>Your chat apps, connected.</span>
              </span>
            </a>
          </li>
          <li>
            <a className="fam-item" href="https://automagik.si/genie/">
              <span className="fam-words">
                <span className="fam-word">
                  <img loading="lazy" className="fam-lock-cream" src="/assets/family/genie-wordmark-cream.svg" alt="Genie" height={24} />
                  <img loading="lazy" className="fam-lock-ink" src="/assets/family/genie-wordmark-ink.svg" alt="Genie" height={24} />
                </span>
                <span>A wish, a branch, a report.</span>
              </span>
            </a>
          </li>
          <li>
            <a className="fam-item" href="https://automagik.si/arca/">
              <span className="fam-words">
                <span className="fam-logo">
                  <img loading="lazy" src="/assets/family/arca-logo-b.svg" alt="Arca" height={20} />
                </span>
                <span>Private agent infrastructure.</span>
              </span>
            </a>
          </li>
          <li>
            <a className="fam-item" href="https://automagik.si/cloud/">
              <span className="fam-words">
                <b>Cloud</b>
                <span>Coming soon.</span>
              </span>
            </a>
          </li>
          <li>
            <a className="fam-item" href="https://automagik.si/mykes/">
              <span className="fam-words">
                <span className="fam-word">
                  <img loading="lazy" className="fam-lock-cream" src="/assets/family/mykes-wordmark-cream.svg" alt="Mykes" height={24} />
                  <img loading="lazy" className="fam-lock-ink" src="/assets/family/mykes-wordmark-ink.svg" alt="Mykes" height={24} />
                </span>
                <span>Coming soon.</span>
              </span>
            </a>
          </li>
        </ul>
      </nav>
    </>
  );
}
