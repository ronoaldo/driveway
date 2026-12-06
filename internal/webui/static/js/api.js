export async function apiRequest(url, options = {}) {
  const resp = await fetch(url, {
    credentials: "same-origin",
    ...options,
  });

  const contentType = resp.headers.get("Content-Type") || "";
  const isJSON = contentType.includes("application/json");
  const text = await resp.text();
  let payload = null;
  if (isJSON) {
    if (text.trim()) {
      try {
        payload = JSON.parse(text);
      } catch {
        if (resp.ok) {
          throw new Error("Resposta JSON inválida do servidor");
        }
        payload = text;
      }
    }
  } else {
    payload = text;
  }

  if (!resp.ok) {
    const msg =
      (payload && typeof payload === "object" && payload.error) ||
      (typeof payload === "string" && payload.trim()) ||
      `Erro HTTP ${resp.status}`;
    const err = new Error(msg);
    err.status = resp.status;
    throw err;
  }
  return payload;
}

export function apiJSON(url, method, body) {
  return apiRequest(url, {
    method,
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}
