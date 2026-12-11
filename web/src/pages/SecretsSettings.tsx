import { useEffect, useState, type FormEvent, type ReactNode } from "react";
import { CircleCheck, Download, Upload } from "lucide-react";
import { api, ApiError, errorMessage } from "../api/client";
import type { ExportSummary, ImportPreview } from "../api/types";
import { Button, Field, Skeleton, cx } from "../components/ui";
import { Dialog } from "../components/overlay";
import { PasswordInput } from "../components/PasswordInput";

// Passphrases live only in component state while a dialog is open; they are
// never cached, stored or logged, and are dropped when the dialog closes.

/** Settings → Move to another PC: export and import every site's variables and saved sign-ins. */
export function SecretsSettings() {
  const [open, setOpen] = useState<"export" | "import" | null>(null);
  return (
    <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
      <div>
        <div className="text-[13.5px] font-semibold text-text">Move to another PC</div>
        <p className="mt-0.5 text-[12.5px] text-muted">Export or import all site variables and saved sign-ins in one encrypted file.</p>
      </div>
      <div className="flex shrink-0 flex-wrap gap-1.5">
        <Button size="sm" icon={<Download aria-hidden className="size-3.5 text-muted" />} onClick={() => setOpen("export")}>
          Export
        </Button>
        <Button size="sm" icon={<Upload aria-hidden className="size-3.5 text-muted" />} onClick={() => setOpen("import")}>
          Import
        </Button>
      </div>
      <ExportDialog open={open === "export"} onClose={() => setOpen(null)} />
      <ImportDialog open={open === "import"} onClose={() => setOpen(null)} />
    </div>
  );
}

// ---- Export ---------------------------------------------------------------

type Strength = "weak" | "ok" | "strong";

/** A plain guess from length and character variety. */
export function passphraseStrength(p: string, min: number): Strength {
  const kinds = [/[a-z]/, /[A-Z]/, /[0-9]/, /[^A-Za-z0-9]/].filter((re) => re.test(p)).length;
  if (p.length < min || kinds < 2 && p.length < min + 6) return "weak";
  if (p.length >= min + 8 || (p.length >= min + 4 && kinds >= 3)) return "strong";
  return "ok";
}

const strengthWord: Record<Strength, string> = { weak: "Weak", ok: "OK", strong: "Strong" };
const strengthTone: Record<Strength, string> = { weak: "text-bad", ok: "text-text", strong: "text-ok" };

function ExportDialog({ open, onClose }: { open: boolean; onClose: () => void }) {
  const [summary, setSummary] = useState<ExportSummary | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [pass, setPass] = useState("");
  const [confirm, setConfirm] = useState("");
  const [errors, setErrors] = useState<{ pass?: string; confirm?: string; form?: string }>({});
  const [busy, setBusy] = useState(false);
  const [saved, setSaved] = useState<string | null>(null);

  useEffect(() => {
    if (!open) return;
    setPass("");
    setConfirm("");
    setErrors({});
    setSaved(null);
    setLoadError(null);
    let live = true;
    api.exportSummary().then(
      (s) => live && setSummary(s),
      (e: unknown) => live && setLoadError(errorMessage(e)),
    );
    return () => {
      live = false;
    };
  }, [open]);

  const min = summary?.minPassphrase ?? 12;
  const strength = pass ? passphraseStrength(pass, min) : null;

  async function submit(e: FormEvent) {
    e.preventDefault();
    const er: typeof errors = {};
    if (pass.length < min) er.pass = `Use at least ${min} characters.`;
    else if (confirm !== pass) er.confirm = "The passphrases don't match.";
    setErrors(er);
    if (Object.keys(er).length) return;
    setBusy(true);
    try {
      const name = await api.exportSecrets(pass);
      setPass("");
      setConfirm("");
      setSaved(name);
    } catch (err) {
      if (err instanceof ApiError && err.fields?.passphrase) setErrors({ pass: err.fields.passphrase });
      else setErrors({ form: errorMessage(err) });
    } finally {
      setBusy(false);
    }
  }

  const close = () => {
    setPass("");
    setConfirm("");
    onClose();
  };

  return (
    <Dialog
      open={open}
      onClose={close}
      title="Export secrets"
      footer={
        saved ? (
          <Button variant="primary" onClick={close}>
            Done
          </Button>
        ) : (
          <>
            <Button onClick={close}>Cancel</Button>
            <Button variant="primary" type="submit" form="export-secrets" busy={busy} disabled={!summary} icon={<Download aria-hidden className="size-4" />}>
              Export
            </Button>
          </>
        )
      }
    >
      {saved ? (
        <p className="flex items-start gap-2 text-[14.5px] text-ok" role="status">
          <CircleCheck aria-hidden className="mt-0.5 size-4 shrink-0" />
          <span>
            Saved <span className="font-mono text-[13.5px] break-all">{saved}</span>
          </span>
        </p>
      ) : (
        <form id="export-secrets" onSubmit={submit} noValidate className="flex flex-col gap-5">
          {loadError ? (
            <p role="alert" className="text-[14px] text-bad">
              {loadError}
            </p>
          ) : summary ? (
            <SummaryList s={summary} />
          ) : (
            <Skeleton className="h-16" />
          )}
          <input type="text" autoComplete="username" value="nextserver-secrets" readOnly hidden />
          <Field
            label="Passphrase"
            error={errors.pass}
            hint={
              strength ? (
                <>
                  Strength: <span className={cx("font-medium", strengthTone[strength])}>{strengthWord[strength]}</span>
                  {pass.length < min && ` · at least ${min} characters`}
                </>
              ) : (
                `At least ${min} characters.`
              )
            }
          >
            {(p) => (
              <PasswordInput
                {...p}
                autoComplete="new-password"
                value={pass}
                onChange={(e) => {
                  setPass(e.target.value);
                  setErrors((x) => ({ ...x, pass: undefined }));
                }}
              />
            )}
          </Field>
          <Field label="Confirm passphrase" error={errors.confirm}>
            {(p) => (
              <PasswordInput
                {...p}
                autoComplete="new-password"
                value={confirm}
                onChange={(e) => {
                  setConfirm(e.target.value);
                  setErrors((x) => ({ ...x, confirm: undefined }));
                }}
              />
            )}
          </Field>
          <p className="text-[13.5px] font-medium text-text">There is no way to recover a lost passphrase.</p>
          {errors.form && (
            <p role="alert" className="text-[14px] text-bad">
              {errors.form}
            </p>
          )}
        </form>
      )}
    </Dialog>
  );
}

function SummaryList({ s }: { s: ExportSummary }) {
  return (
    <dl className="flex flex-col gap-2 text-[14px]">
      <SummaryRow label="Sites">
        {s.sites} {s.sites === 1 ? "site" : "sites"} · {s.variables} {s.variables === 1 ? "variable" : "variables"}
      </SummaryRow>
      {s.includes.length > 0 && <SummaryRow label="Also">{s.includes.join(", ")}</SummaryRow>}
      {s.excludes.length > 0 && (
        <SummaryRow label="Left out">
          <span className="text-muted">{s.excludes.join("; ")}</span>
        </SummaryRow>
      )}
    </dl>
  );
}

function SummaryRow({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex flex-col gap-0.5 sm:flex-row sm:gap-4">
      <dt className="w-20 shrink-0 text-muted">{label}</dt>
      <dd className="min-w-0 break-words">{children}</dd>
    </div>
  );
}

// ---- Import ---------------------------------------------------------------

function readBase64(file: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const r = new FileReader();
    r.onload = () => resolve(String(r.result)); // a data: URL; the server accepts the prefix
    r.onerror = () => reject(new ApiError(0, "file", "The file couldn't be read."));
    r.readAsDataURL(file);
  });
}

function ImportDialog({ open, onClose }: { open: boolean; onClose: () => void }) {
  const [file, setFile] = useState<File | null>(null);
  const [data, setData] = useState<string | null>(null);
  const [pass, setPass] = useState("");
  const [preview, setPreview] = useState<ImportPreview | null>(null);
  const [errors, setErrors] = useState<{ file?: string; pass?: string; form?: string }>({});
  const [busy, setBusy] = useState<"preview" | "import" | null>(null);

  useEffect(() => {
    if (!open) return;
    setFile(null);
    setData(null);
    setPass("");
    setPreview(null);
    setErrors({});
  }, [open]);

  const close = () => {
    setPass("");
    setData(null);
    onClose();
  };

  async function run(kind: "preview" | "import") {
    const er: typeof errors = {};
    if (!file) er.file = "Choose the exported file.";
    if (!pass) er.pass = "Type the passphrase.";
    setErrors(er);
    if (Object.keys(er).length) return;
    setBusy(kind);
    try {
      const b64 = data ?? (await readBase64(file!));
      setData(b64);
      const p = kind === "preview" ? await api.previewImport(b64, pass) : await api.applyImport(b64, pass);
      setPreview(p);
      if (p.applied) setPass("");
    } catch (err) {
      if (err instanceof ApiError && (err.fields?.passphrase || err.fields?.file)) {
        setErrors({ pass: err.fields.passphrase, file: err.fields.file });
        setPreview(null);
      } else setErrors({ form: errorMessage(err) });
    } finally {
      setBusy(null);
    }
  }

  const applied = !!preview?.applied;
  const nothing = preview && !preview.sites.some((s) => s.exists && (s.add.length || s.overwrite.length)) && !preview.items.some((i) => i.action === "add" || i.action === "overwrite");

  return (
    <Dialog
      open={open}
      onClose={close}
      title={applied ? "Imported" : "Import secrets"}
      footer={
        applied ? (
          <Button variant="primary" onClick={close}>
            Done
          </Button>
        ) : (
          <>
            <Button onClick={close}>Cancel</Button>
            {preview ? (
              <Button variant="primary" busy={busy === "import"} disabled={!!nothing} onClick={() => void run("import")}>
                Import
              </Button>
            ) : (
              <Button variant="primary" type="submit" form="import-secrets" busy={busy === "preview"}>
                Preview
              </Button>
            )}
          </>
        )
      }
    >
      {!applied && (
        <form
          id="import-secrets"
          noValidate
          className="flex flex-col gap-5"
          onSubmit={(e) => {
            e.preventDefault();
            void run("preview");
          }}
        >
          <input type="text" autoComplete="username" value="nextserver-secrets" readOnly hidden />
          <Field label="File" error={errors.file}>
            {(p) => (
              <input
                {...p}
                type="file"
                accept=".nxsecrets,application/octet-stream"
                aria-invalid={p.invalid || undefined}
                onChange={(e) => {
                  setFile(e.target.files?.[0] ?? null);
                  setData(null);
                  setPreview(null);
                  setErrors((x) => ({ ...x, file: undefined }));
                }}
                className="block w-full min-w-0 text-[14px] text-muted file:mr-3 file:h-9 file:cursor-pointer file:rounded-control file:border file:border-solid file:border-line-strong file:bg-surface file:px-3.5 file:text-sm file:font-medium file:text-text hover:file:bg-subtle"
              />
            )}
          </Field>
          <Field label="Passphrase" error={errors.pass}>
            {(p) => (
              <PasswordInput
                {...p}
                autoComplete="current-password"
                value={pass}
                onChange={(e) => {
                  setPass(e.target.value);
                  setPreview(null);
                  setErrors((x) => ({ ...x, pass: undefined }));
                }}
              />
            )}
          </Field>
        </form>
      )}
      {preview && <PreviewList p={preview} />}
      {nothing && !applied && <p className="text-[14px] text-muted">Nothing would change on this PC.</p>}
      {errors.form && (
        <p role="alert" className="text-[14px] text-bad">
          {errors.form}
        </p>
      )}
    </Dialog>
  );
}

const actionWord: Record<string, string> = { add: "Added", overwrite: "Replaced", unchanged: "Unchanged", skip: "Skipped", failed: "Failed" };
const actionWordBefore: Record<string, string> = { add: "Add", overwrite: "Replace", unchanged: "Unchanged", skip: "Skip", failed: "Failed" };

function PreviewList({ p }: { p: ImportPreview }) {
  const words = p.applied ? actionWord : actionWordBefore;
  return (
    <div className="flex max-h-[45vh] flex-col gap-4 overflow-y-auto rounded-card border border-line p-4 text-[14px] ns-fade-in">
      {p.sites.length > 0 && (
        <ul className="flex flex-col gap-3" aria-label="Sites">
          {p.sites.map((s) => (
            <li key={s.name} className="flex flex-col gap-0.5">
              <p className="font-medium">
                {s.name}
                {!s.exists && <span className="font-normal text-muted"> · not on this PC</span>}
              </p>
              {s.exists ? (
                <>
                  <Names label={p.applied ? "Added" : "Add"} names={s.add} />
                  <Names label={p.applied ? "Replaced" : "Replace"} names={s.overwrite} />
                  <Names label="Unchanged" names={s.unchanged} muted />
                  {!s.add.length && !s.overwrite.length && !s.unchanged.length && <p className="text-muted">No variables</p>}
                </>
              ) : (
                <Names label="Skipped" names={s.skip} muted />
              )}
            </li>
          ))}
        </ul>
      )}
      {p.items.length > 0 && (
        <ul className={cx("flex flex-col gap-1.5", p.sites.length > 0 && "border-t border-line pt-3")} aria-label="Sign-ins">
          {p.items.map((i) => (
            <li key={`${i.kind}:${i.name}`} className="flex flex-col">
              <p>
                <span className="font-medium break-all">{i.name}</span>
                <span className={cx(i.action === "failed" ? "font-medium text-bad" : i.action === "skip" || i.action === "unchanged" ? "text-muted" : "text-text")}>
                  {" "}
                  · {words[i.action] ?? i.action}
                </span>
              </p>
              {i.reason && <p className="text-[13px] text-muted">{i.reason}</p>}
            </li>
          ))}
        </ul>
      )}
      {!p.sites.length && !p.items.length && <p className="text-muted">The file is empty.</p>}
    </div>
  );
}

function Names({ label, names, muted }: { label: string; names: string[]; muted?: boolean }) {
  if (!names.length) return null;
  return (
    <p className={cx("break-words", muted && "text-muted")}>
      <span className="text-muted">{label}:</span> <span className="font-mono text-[12.5px]">{names.join(", ")}</span>
    </p>
  );
}
