// A stand-in dev server for the 预览 test: started by the fake claude's
// "serve", it listens on a free loopback port and records the Cookie header
// of every request it gets (the hub's cookie must never arrive here).
import { createServer } from "node:http";
import { appendFileSync } from "node:fs";

const logFile = process.argv[2];
const parent = process.ppid;
const srv = createServer((req, res) => {
  appendFileSync(logFile, JSON.stringify({ path: req.url, host: req.headers.host, cookie: req.headers.cookie ?? "" }) + "\n");
  res.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
  res.end("<!doctype html><title>dev</title><h1>预览成功</h1>");
});
srv.listen(0, "127.0.0.1", () => console.log(`dev server on 127.0.0.1:${srv.address().port}`));
// end with the session: when the fake claude is gone, so is this
setInterval(() => process.ppid !== parent && process.exit(0), 300);
setTimeout(() => process.exit(0), 10 * 60 * 1000);
