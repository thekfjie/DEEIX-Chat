"use client";

import * as React from "react";
import { useRouter } from "next/navigation";
import { useTranslations } from "next-intl";

import { Button } from "@/components/ui/button";
import { SpinnerLabel } from "@/components/ui/spinner";
import { DEFAULT_AUTH_NEXT_PATH, normalizeAuthNextPath } from "@/shared/auth/local-path";
import { writeSessionSnapshot } from "@/shared/auth/session";
import { AppLogo } from "@/shared/components/app-logo";
import { consumeImpersonationToken } from "@/shared/api/auth";
import { useLocalizedErrorMessage } from "@/i18n/use-localized-error";

export function ImpersonationLoginPage() {
  const t = useTranslations("login.impersonationCallback");
  const resolveErrorMessage = useLocalizedErrorMessage();
  const router = useRouter();
  const handledRef = React.useRef(false);
  const [error, setError] = React.useState("");

  React.useEffect(() => {
    if (handledRef.current) {
      return;
    }
    handledRef.current = true;

    const params = new URLSearchParams(window.location.hash.slice(1) || window.location.search);
    const token = params.get("token")?.trim() ?? "";
    const nextPath = normalizeAuthNextPath(params.get("next"), DEFAULT_AUTH_NEXT_PATH);
    window.history.replaceState(null, "", window.location.pathname);
    if (!token) {
      setError(t("missingToken"));
      return;
    }

    void consumeImpersonationToken(token)
      .then((result) => {
        writeSessionSnapshot({
          accessToken: result.accessToken,
          sessionID: result.sessionID,
        });
        router.replace(nextPath);
      })
      .catch((caught) => {
        setError(resolveErrorMessage(caught, t("failed")));
      });
  }, [resolveErrorMessage, router, t]);

  return (
    <main className="flex min-h-screen items-center justify-center px-4 py-8 text-foreground">
      <div className="w-full max-w-[360px]">
        <div className="flex flex-col items-center text-center">
          <AppLogo width={32} height={32} priority className="h-9 w-auto" />
        </div>

        {error ? (
          <div className="mt-7 space-y-5 text-center">
            <div className="space-y-2">
              <h1 className="text-xl font-semibold leading-7">{t("errorTitle")}</h1>
              <p className="break-words text-sm leading-6 text-muted-foreground">{error}</p>
            </div>
            <Button
              type="button"
              className="h-9 w-full rounded-md bg-foreground text-sm font-semibold text-background shadow-none hover:bg-foreground/90"
              onClick={() => router.replace("/login")}
            >
              {t("backToLogin")}
            </Button>
          </div>
        ) : (
          <div className="mt-7 flex flex-col items-center gap-3 text-center text-sm text-muted-foreground">
            <SpinnerLabel>{t("loading")}</SpinnerLabel>
            <p>{t("loadingDescription")}</p>
          </div>
        )}
      </div>
    </main>
  );
}
