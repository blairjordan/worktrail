"""Translate Responses namespace declarations for llama.cpp's flat function API."""

from collections import Counter
import contextlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import threading
import urllib.error
import urllib.request


def runnable_tools(request):
    tools = list(request.get("tools", []))
    history = []
    for item in request.get("input", []):
        if item.get("type") == "additional_tools":
            tools.extend(item["tools"])
        else:
            history.append(item)
    return tools, history


def signature(request):
    tools, _ = runnable_tools(request)
    kinds = Counter(tool.get("type") for tool in tools)
    names = {tool.get("name") for tool in tools}
    brief = "mcp__worktrail__brief" in names or any(
        tool.get("type") == "namespace" and tool.get("name") in {"mcp__worktrail", "worktrail"}
        and any(nested.get("name") in {"brief", "mcp__worktrail__brief"} for nested in tool.get("tools", []))
        for tool in tools)
    return f"functions={kinds['function']} namespaces={kinds['namespace']} search={kinds['tool_search']} brief_declared={brief}"


def prepare(request):
    tools, history = runnable_tools(request)
    functions = {}
    routes = {}
    for tool in tools:
        kind = tool.get("type")
        if kind == "tool_search":
            raise ValueError("local model catalog advertised unsupported tool search")
        if kind not in {"namespace", "function"}:
            continue
        namespace = tool["name"] if kind == "namespace" else None
        for fn in (tool["tools"] if namespace else [tool]):
            if fn.get("type", "function") != "function":
                continue
            name = fn["name"]
            wire = namespace + "__" + name if namespace else name
            route = (namespace, name)
            if wire in routes and routes[wire] != route:
                raise ValueError("ambiguous local model function name")
            routes[wire] = route
            functions[wire] = dict(fn, type="function", name=wire)
    for item in history:
        if item.get("type") == "function_call" and item.get("namespace"):
            item["name"] = item.pop("namespace") + "__" + item["name"]
    return dict(request, input=history, tools=list(functions.values())), routes


def restore(event, routes):
    items = []
    if isinstance(event.get("item"), dict):
        items.append(event["item"])
    if isinstance(event.get("response"), dict):
        items.extend(event["response"].get("output", []))
    for item in items:
        if item.get("type") == "function_call" and item.get("name") in routes:
            namespace, name = routes[item["name"]]
            if namespace:
                item.update(namespace=namespace, name=name)


@contextlib.contextmanager
def local_responses(upstream, fixture_key):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_POST(self):
            if self.path != "/v1/responses":
                return self.send_error(404)
            if self.headers.get("Authorization") != "Bearer " + fixture_key:
                return self.send_error(401)
            try:
                length = int(self.headers.get("Content-Length", "0"))
                if not 0 < length <= 4 * 1024 * 1024:
                    return self.send_error(413)
                request = json.loads(self.rfile.read(length))
                print("Codex local provider: " + signature(request), flush=True)
                payload, routes = prepare(request)
                query = urllib.request.Request(upstream.rstrip("/") + "/responses",
                    data=json.dumps(payload).encode(), headers={"Content-Type": "application/json"})
                stream = opener.open(query, timeout=480)
            except urllib.error.HTTPError as error:
                print(f"Local inference HTTP status={error.code}", flush=True)
                return self.send_error(error.code)
            except (OSError, ValueError, KeyError, TypeError) as error:
                print(f"Local inference translation failed ({type(error).__name__})", flush=True)
                return self.send_error(502)
            with stream:
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.send_header("Connection", "close")
                self.end_headers()
                try:
                    for line in stream:
                        if line.startswith(b"data:") and line[5:].strip() != b"[DONE]":
                            event = json.loads(line[5:])
                            restore(event, routes)
                            line = b"data: " + json.dumps(event).encode() + b"\n"
                        self.wfile.write(line)
                        self.wfile.flush()
                except (OSError, ValueError):
                    return

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}/v1"
        finally:
            server.shutdown()
            thread.join(timeout=5)
