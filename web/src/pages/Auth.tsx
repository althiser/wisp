import { useState, type FormEvent, type ReactNode } from "react";
import { useLocation } from "wouter";
import { api, ApiError, errorMessage } from "../api/client";
import type { Session } from "../api/types";
import { Button, Field } from "../components/ui";
import { Logo } from "../components/Logo";
import { PasswordInput } from "../components/PasswordInput";

function AuthFrame({ title, children }: { title: string; children: ReactNode }) {
  return (
    <div className="flex min-h-dvh items-start justify-center px-4 pt-[14vh] sm:items-center sm:pt-0">
      <div className="w-full max-w-[360px] pb-[10vh]">
        <div className="mb-6 flex items-center gap-3 text-lg font-semibold">
          <Logo className="size-10" />
          WISP
        </div>
        <h1 className="mb-8 text-2xl font-semibold">{title}</h1>
        {children}
      </div>
    </div>
  );
}

export function Setup({ onDone }: { onDone: (s: Session) => void }) {
  const [, navigate] = useLocation();
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [errors, setErrors] = useState<{ password?: string; confirm?: string; form?: string }>({});
  const [busy, setBusy] = useState(false);

  async function submit(e: FormEvent) {
    e.preventDefault();
    const next: typeof errors = {};
    if (password.length < 8) next.password = "Use at least 8 characters.";
    else if (confirm !== password) next.confirm = "The passwords don't match.";
    setErrors(next);
    if (next.password || next.confirm) return;
    setBusy(true);
    try {
      const s = await api.setup(password);
      navigate("/", { replace: true });
      onDone(s);
    } catch (err) {
      setErrors(err instanceof ApiError && err.fields?.password ? { password: err.fields.password } : { form: errorMessage(err) });
      setBusy(false);
    }
  }

  return (
    <AuthFrame title="Set an admin password">
      <form onSubmit={submit} className="flex flex-col gap-5" noValidate>
        <Field label="Password" hint="At least 8 characters." error={errors.password}>
          {(p) => (
            <PasswordInput {...p} autoFocus autoComplete="new-password" value={password} onChange={(e) => setPassword(e.target.value)} />
          )}
        </Field>
        <Field label="Confirm password" error={errors.confirm}>
          {(p) => <PasswordInput {...p} autoComplete="new-password" value={confirm} onChange={(e) => setConfirm(e.target.value)} />}
        </Field>
        {errors.form && (
          <p role="alert" className="text-sm text-bad">
            {errors.form}
          </p>
        )}
        <Button type="submit" variant="primary" size="lg" busy={busy} className="mt-1 w-full">
          Continue
        </Button>
      </form>
    </AuthFrame>
  );
}

export function Login({ onDone }: { onDone: (s: Session) => void }) {
  const [password, setPassword] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (!password) {
      setError("Enter your password.");
      return;
    }
    setBusy(true);
    try {
      onDone(await api.login(password));
    } catch (err) {
      setError(err instanceof ApiError && err.code === "wrong_password" ? "That password isn't right." : errorMessage(err));
      setBusy(false);
    }
  }

  return (
    <AuthFrame title="Sign in">
      <form onSubmit={submit} className="flex flex-col gap-5" noValidate>
        <Field label="Password" error={error}>
          {(p) => (
            <PasswordInput
              {...p}
              autoFocus
              autoComplete="current-password"
              value={password}
              onChange={(e) => {
                setPassword(e.target.value);
                setError(null);
              }}
            />
          )}
        </Field>
        <Button type="submit" variant="primary" size="lg" busy={busy} className="mt-1 w-full">
          Sign in
        </Button>
      </form>
    </AuthFrame>
  );
}
