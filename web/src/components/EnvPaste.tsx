import { useState } from "react";
import { api, errorMessage } from "../api/client";
import { Button, Textarea } from "./ui";

/** Paste box for .env text. The backend parses it so there is one parser. */
export function EnvPaste({
  onParsed,
  onCancel,
}: {
  onParsed: (vars: { key: string; value: string }[]) => void;
  onCancel: () => void;
}) {
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function add() {
    if (!text.trim()) {
      onCancel();
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const r = await api.parseEnv(text);
      if (r.invalid.length) {
        const first = r.invalid[0]!;
        setError(
          r.invalid.length === 1
            ? `Line ${first.line} isn't KEY=value. ${first.reason}`
            : `${r.invalid.length} lines aren't KEY=value, starting at line ${first.line}.`,
        );
        if (r.vars.length === 0) return;
      }
      onParsed(r.vars);
      if (!r.invalid.length) setText("");
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="flex flex-col gap-3 ns-fade-in">
      <Textarea
        mono
        rows={6}
        autoFocus
        aria-label="Paste .env contents"
        placeholder={"DATABASE_URL=postgres://…\nNEXT_PUBLIC_SITE_URL=https://…"}
        spellCheck={false}
        value={text}
        invalid={!!error}
        onChange={(e) => setText(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) void add();
        }}
      />
      {error && (
        <p role="alert" className="text-[13px] text-bad">
          {error}
        </p>
      )}
      <div className="flex gap-2">
        <Button size="sm" variant="primary" onClick={() => void add()} busy={busy}>
          Add variables
        </Button>
        <Button size="sm" variant="ghost" onClick={onCancel}>
          Cancel
        </Button>
      </div>
    </div>
  );
}
