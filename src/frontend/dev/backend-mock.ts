import type { Group, Interfaces, Rule, Subscription } from "../src/types.ts";

const PORT = 6969;
const TOKEN = "magitrickle_mock_token_2026";

const interfaces: Interfaces["interfaces"] = [
  { id: "blackhole" },
  { id: "direct" },
  { id: "nwg0" },
  { id: "longinterf" },
  { id: "eth1" },
  { id: "wg0", name: "WireGuard Interface" },
];

const randomId = () => crypto.randomUUID().slice(0, 8);
const randomRules = (): Rule[] =>
  Array.from({ length: 5 + Math.floor(Math.random() * 50) }, () => ({
    id: randomId(),
    name: "",
    rule: `mock.rule.${randomId()}.com`,
    type: Math.random() < 0.5 ? "namespace" : "domain",
    enable: true,
  }));
const now = () => Math.floor(Date.now() / 1000);

let groups: Group[] = ["nwg0", "wg0"].map((id, i) => ({
  id: randomId(),
  name: `Group ${i + 1}`,
  color: ["#4f8cff", "#ff8a3d"][i],
  interface: id,
  enable: true,
  rules: randomRules(),
}));
let subscriptions: Subscription[] = [
  {
    id: "a1b2c3d4",
    name: "Bad Bad Services",
    interface: "blackhole",
    enable: true,
    url: "https://services.should.be.blocked.com",
    lastUpdate: now(),
    interval: 86400,
    rules: randomRules(),
  },
];
let settings = { fetchInterface: "" };

// Every other save and download fails, to show how the interface reports it.
let attempts = 0;
const fails = () => attempts++ % 2 === 1;
const error = (status: number, message: string) => Response.json({ error: message }, { status });

async function respond(request: Request, { pathname }: URL): Promise<Response> {
  const body = request.body ? await request.json() : undefined;
  const sync = pathname.match(/^\/subscriptions\/(\w+)\/sync$/);
  if (request.method === "POST" && sync) {
    const item = subscriptions.find(({ id }) => id === sync[1]);
    if (!item) return error(404, "subscription not found");
    Object.assign(item, body, { rules: randomRules(), lastUpdate: now() });
    return Response.json({ url: item.url, rules: item.rules, lastUpdate: item.lastUpdate });
  }

  switch (`${request.method} ${pathname}`) {
    case "GET /system/interfaces":
      return Response.json({ interfaces });
    case "GET /system/routing":
      return Response.json({ suspended: [] });
    case "GET /groups":
      return Response.json({ groups });
    case "PUT /groups":
      await new Promise((resolve) => setTimeout(resolve, 2000));
      if (fails()) return error(500, "mock error");
      groups = body.groups;
      return Response.json({ groups });
    case "GET /subscriptions":
      return Response.json({ subscriptions });
    case "PUT /subscriptions":
      // The interface leaves out the rules that it did not change.
      subscriptions = body.subscriptions.map((item: Subscription) => ({
        ...subscriptions.find(({ id }) => id === item.id),
        ...item,
      }));
      return Response.json({});
    case "POST /subscriptions":
      subscriptions.push(body);
      return Response.json({ subscription: body });
    case "GET /subscriptions/rules":
      return fails() ? error(502, "mock error") : Response.json({ rules: randomRules() });
    case "GET /subscriptions/settings":
      return Response.json(settings);
    case "PUT /subscriptions/settings":
      settings = body;
      return Response.json(settings);
  }
  return error(404, "not found");
}

async function handle(request: Request): Promise<Response> {
  const url = new URL(request.url);
  url.pathname = url.pathname.replace("/api/v1", "");
  console.log(request.method, url.pathname);

  if (url.pathname === "/auth") {
    if (request.method === "GET") return Response.json({ enabled: true });
    const { login, password } = await request.json();
    return login === "root" && password === "keenetic"
      ? Response.json({ token: TOKEN })
      : error(403, "Invalid credentials");
  }
  return request.headers.get("Authorization") === `Bearer ${TOKEN}`
    ? respond(request, url)
    : error(401, "Unauthorized");
}

Deno.serve({ port: PORT }, async (request) => {
  const response =
    request.method === "OPTIONS" ? new Response(null, { status: 204 }) : await handle(request);
  response.headers.set("Access-Control-Allow-Origin", "*");
  response.headers.set("Access-Control-Allow-Headers", "*, Authorization, Content-Type");
  response.headers.set("Access-Control-Allow-Methods", "GET, POST, PUT");
  return response;
});
