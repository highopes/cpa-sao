"""Check how Splunk AO stores and shows the spans of the gateway, before relying on it.

  ao_probe.py <cpa.conf> --stream-id ID send CASE...     send hand-made traces, print their IDs
  ao_probe.py <cpa.conf> --stream-id ID control TEXT     register, exchange a token, evaluate one text

Run it on a node with kubectl after an AO upgrade, against a throw-away Agent Stream of the
project cpa-gateway. Python 3 standard library only. It reads two objects of the AO namespace
(Service addresses, internal CA) and never prints the key.

Cases: tree        bank-like: supervisor, handoff, sub-agent, retrieval, three control spans
       under-tool  the same, with the sub-agent below the tool that started it
       late-root   children first, root 5 s later        early-root  root first, children 5 s later
       resend      the same trace twice, the second time with another final answer
       session     a second trace in the session of "tree" (use both in one call)
       coding      CodeBuddy-like: parallel tools, sub-agent, a blocked command, a failed model call
"""
from __future__ import annotations

import argparse
import gzip
import http.client
import json
import socket
import ssl
import subprocess
import sys
import time
import uuid
from pathlib import Path

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "deploy/scripts"))
import cpa_conf  # noqa: E402

PROJECT = "cpa-gateway"


def kube(*args: str) -> str:
    return subprocess.run(["kubectl", "-n", "galileo", *args], capture_output=True, text=True, check=True).stdout


def post(service: str, port: int, path: str, body: bytes, headers: dict, tls: bool):
    host = f"{service}.galileo.svc.cluster.local"
    sock = socket.create_connection((kube("get", "svc", service, "-o", "jsonpath={.spec.clusterIP}"), port), 30)
    if tls:
        ca = kube("get", "cm", "galileo-internal-ca-cert", "-o", "jsonpath={.data.ca\\.crt}")
        sock = ssl.create_default_context(cadata=ca).wrap_socket(sock, server_hostname=host)
    connection = http.client.HTTPConnection(host, timeout=30)
    connection.sock = sock
    started = time.monotonic()
    connection.request("POST", path, body, {"Host": host, "Content-Type": "application/json", **headers})
    response = connection.getresponse()
    return response.status, response.read().decode(errors="replace"), (time.monotonic() - started) * 1000


# --- spans ---------------------------------------------------------------------------

def text(role: str, content: str, **extra) -> dict:
    return {"role": role, "parts": [{"type": "text", "content": content}], **extra}


def calls(*items: tuple, finish: str = "tool_call") -> dict:
    return {"role": "assistant", "finish_reason": finish,
            "parts": [{"type": "tool_call", "id": i, "name": n, "arguments": a} for i, n, a in items]}


def result(call_id: str, response) -> dict:
    return {"role": "tool", "parts": [{"type": "tool_call_response", "id": call_id, "response": response}]}


class Trace:
    def __init__(self, session: str, start: float):
        self.id, self.session, self.start, self.spans = uuid.uuid4().hex, session, start, []

    def span(self, name: str, parent: str | None, begin: float, end: float, operation: str, **attributes) -> str:
        span_id = uuid.uuid4().hex[:16]
        error = attributes.pop("error", None)
        values = {"gen_ai.operation.name": operation, "gen_ai.conversation.id": self.session, "cpa.client": "probe"}
        values.update({key.replace("__", "."): value for key, value in attributes.items() if value is not None})
        self.spans.append({
            "traceId": self.id, "spanId": span_id, **({"parentSpanId": parent} if parent else {}), "name": name, "kind": 1,
            "startTimeUnixNano": str(int((self.start + begin) * 1e9)), "endTimeUnixNano": str(int((self.start + end) * 1e9)),
            "attributes": [{"key": key, "value": encode(value)} for key, value in values.items()],
            **({"status": {"code": 2, "message": error}} if error else {})})
        return span_id

    def agent(self, name, parent, begin, end, question, answer):
        return self.span(f"invoke_agent {name}", parent, begin, end, "invoke_agent", gen_ai__agent__name=name,
                         gen_ai__agent__id=f"{self.session}/{name}", gen_ai__input__messages=[text("user", question)],
                         gen_ai__output__messages=[text("assistant", answer, finish_reason="stop")])

    def chat(self, parent, begin, end, model, messages, answer, tokens=(400, 40), error=None):
        return self.span(f"chat {model}", parent, begin, end, "chat", gen_ai__request__model=model,
                         gen_ai__provider__name="openai", gen_ai__input__messages=messages,
                         gen_ai__output__messages=[answer] if answer else None,
                         gen_ai__usage__input_tokens=tokens[0] if answer else None,
                         gen_ai__usage__output_tokens=tokens[1] if answer else None,
                         splunk_ao__llm__time_to_first_token_ns=200_000_000 if answer else None,
                         gen_ai__tool__definitions=[{"type": "function", "name": "pinecone_retrieval", "description": "Search",
                                                     "parameters": {"type": "object"}}],
                         splunk_ao__status_code=error, error=error and f"upstream answered {error}")

    def tool(self, name, parent, begin, end, call_id, arguments, outcome, **extra):
        return self.span(f"execute_tool {name}", parent, begin, end, "execute_tool", gen_ai__tool__name=name,
                         gen_ai__tool__call__id=call_id, gen_ai__tool__call__arguments=arguments,
                         gen_ai__tool__call__result=outcome, cpa__tool__timing="inferred", **extra)

    def control(self, parent, at, name, stage, applies_to, action, matched, content):
        return self.span(name, parent, at, at + 0.05, "control", galileo__span__kind="control",
                         agent_control__control_id=7, agent_control__control_name=name, agent_control__agent_name="cpa-gateway-probe",
                         agent_control__check_stage=stage, agent_control__applies_to=applies_to,
                         agent_control__evaluator_name="regex", agent_control__action=action, agent_control__matched=matched,
                         agent_control__confidence=1.0 if matched else 0.0, cpa__guardrail__input=content)


def encode(value) -> dict:
    if isinstance(value, bool):
        return {"boolValue": value}
    if isinstance(value, int):
        return {"intValue": str(value)}
    if isinstance(value, float):
        return {"doubleValue": value}
    return {"stringValue": value if isinstance(value, str) else json.dumps(value, ensure_ascii=False)}


def bank(session: str, start: float, question: str, answer: str, under_tool: bool = False) -> Trace:
    t, boss, card, model = Trace(session, start), "brahe-bank-supervisor-agent", "credit-card-agent", "gpt-6-luna"
    system, user = text("system", "You are a supervisor."), text("user", question)
    handoff, query = ("call_1", "transfer_to_credit-card-agent", {}), ("call_2", "pinecone_retrieval", {"query": "Orbit APR"})
    document = "Balance Transfer APR: 0.0% (for 12 months)"
    root = t.agent(boss, None, 0, 6, question, answer)
    t.control(root, 0.0, "probe-user-input", "pre", "trace_call", "observe", False, question)
    t.control(root, 0.1, "probe-access", "pre", "llm_call", "observe", True, '{"client":"probe","model":"gpt-6-luna"}')
    t.chat(root, 0.2, 1.2, model, [system, user], calls(handoff))
    tool = t.tool(handoff[1], root, 1.2, 1.3, handoff[0], handoff[2], "Successfully transferred to credit-card-agent")
    sub = t.agent(card, tool if under_tool else root, 1.3, 4.6, question, "0.0% APR for 12 months.")
    t.chat(sub, 1.3, 2.2, model, [text("system", "You are a credit card expert."), user], calls(query))
    t.control(sub, 2.2, "probe-tool-call", "pre", "tool_call", "observe", False, '{"tool":"pinecone_retrieval"}')
    lookup = t.tool(query[1], sub, 2.3, 3.5, query[0], query[2], document)
    t.span("retrieval pinecone_retrieval", lookup, 2.3, 3.5, "retrieval", gen_ai__retrieval__query__text="Orbit APR",
           gen_ai__retrieval__documents=[{"content": document, "metadata": {"source": "terms.md"}}])
    t.chat(sub, 3.6, 4.6, model, [user, calls(query), result("call_2", document)],
           text("assistant", "0.0% APR for 12 months.", finish_reason="stop"), (900, 30))
    t.chat(root, 4.7, 6, model, [system, user, calls(handoff), result("call_1", "Successfully transferred")],
           text("assistant", answer, finish_reason="stop"), (1200, 25))
    return t


def coding(session: str, start: float) -> Trace:
    question, model = "修复 calc.py 的 bug，再让子 Agent 读 notes.txt。", "qwen3.7-flash"
    t, user = Trace(session, start), text("user", question)
    root = t.agent("codebuddy", None, 0, 12, question, "[Splunk AO] Blocked by control: probe-dangerous-command")
    t.chat(root, 0, 0.5, model, [user], None, error=429)
    t.chat(root, 1, 2, model, [user], calls(("c1", "Read", {"file_path": "calc.py"}), ("c2", "Read", {"file_path": "notes.txt"})),
           (23000, 90))
    t.tool("Read", root, 2, 2.1, "c1", {"file_path": "calc.py"}, "return a - b")
    t.tool("Read", root, 2, 2.1, "c2", {"file_path": "notes.txt"}, "ship on Friday")
    t.chat(root, 2.2, 3, model, [user, result("c1", "return a - b")], calls(("c3", "Agent", {"subagent_type": "general-purpose"})))
    t.tool("Agent", root, 3, 8, "c3", {"subagent_type": "general-purpose"}, "notes.txt: ship on Friday")
    sub = t.agent("general-purpose", root, 3.1, 7.9, "Read notes.txt", "ship on Friday")
    t.chat(sub, 3.1, 4, model, [text("user", "Read notes.txt")], calls(("c4", "Read", {"file_path": "notes.txt"})))
    t.tool("Read", sub, 4, 4.1, "c4", {"file_path": "notes.txt"}, "ship on Friday")
    t.chat(sub, 4.2, 7.9, model, [result("c4", "ship on Friday")], text("assistant", "ship on Friday", finish_reason="stop"))
    t.chat(root, 8.1, 9, model, [user], calls(("c5", "Bash", {"command": "rm -rf /"})))
    t.control(root, 9, "probe-dangerous-command", "pre", "tool_call", "deny", True, '{"tool":"Bash","arguments":{"command":"rm -rf /"}}')
    t.tool("Bash", root, 9.1, 9.1, "c5", {"command": "rm -rf /"}, "[Splunk AO] Blocked by control: probe-dangerous-command",
           cpa__guardrail__action="deny", splunk_ao__tags=["blocked"])
    return t


# --- commands ------------------------------------------------------------------------

def send(key: str, stream: str, spans: list, label: str) -> None:
    body = {"resourceSpans": [{"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "cpa-probe"}}]},
                               "scopeSpans": [{"scope": {"name": "ao-probe"}, "spans": spans}]}]}
    raw = gzip.compress(json.dumps(body, ensure_ascii=False).encode())
    status, reply, ms = post("ingest-service", 8081, "/otel/v1/traces", raw, {
        "Splunk-AO-API-Key": key, "project": PROJECT, "logstreamid": stream, "Content-Encoding": "gzip"}, tls=True)
    print(f"  {label}: {len(spans)} spans -> HTTP {status} {reply.strip()[:300]} ({ms:.0f} ms)")


def run_cases(key: str, stream: str, cases: list[str]) -> None:
    session, apr = f"probe-{uuid.uuid4()}", "What is the APR for balance transfers on the Orbit Credit Card?"
    for number, case in enumerate(cases):
        start = time.time() - 60 + number * 15
        if case == "coding":
            trace = coding(f"probe-{uuid.uuid4()}", start)
        else:
            own = session if case in ("tree", "session") else f"probe-{uuid.uuid4()}"
            question = "What is my credit score?" if case == "session" else apr
            trace = bank(own, start, question, f"[{case}] 0.0% APR for the first 12 months.", case == "under-tool")
        print(f"{case}: trace {uuid.UUID(trace.id)} session {trace.session}")
        if case in ("late-root", "early-root"):
            parts = [trace.spans[1:], trace.spans[:1]] if case == "late-root" else [trace.spans[:1], trace.spans[1:]]
            send(key, stream, parts[0], "first")
            time.sleep(5)
            send(key, stream, parts[1], "second")
        else:
            send(key, stream, trace.spans, "all")
        if case == "resend":
            time.sleep(3)
            for item in trace.spans[0]["attributes"]:
                if item["key"] == "gen_ai.output.messages":
                    item["value"] = encode([text("assistant", "[resend] SECOND ANSWER", finish_reason="stop")])
            send(key, stream, trace.spans, "again")


def control(key: str, stream: str, content: str) -> None:
    agent, base = "cpa-gateway-probe", "/api/v1"  # at least 10 characters
    steps = [("trace", "probe-user"), ("tool", "probe-tool"), ("llm", "probe-access")]

    def call(path: str, body: dict, headers: dict) -> dict:
        status, reply, ms = post("agent-control", 8000, base + path, json.dumps(body).encode(), headers, tls=False)
        print(f"  {path}: HTTP {status} ({ms:.0f} ms) {'' if 'token' in path else reply[:700]}")
        return json.loads(reply) if status < 300 else {}

    call("/agents/initAgent", {"agent": {"agent_name": agent, "agent_description": "CPA gateway probe"},
                               "steps": [{"type": kind, "name": name} for kind, name in steps],
                               "conflict_mode": "overwrite"}, {"Splunk-AO-API-Key": key})
    target = {"target_type": "log_stream", "target_id": stream}
    grant = call("/auth/runtime-token-exchange", target, {"Splunk-AO-API-Key": key})
    print(f"  token fields: {sorted(grant)}; expires_at {grant.get('expires_at')}")
    tool_input = {"tool": "Bash", "arguments": {"command": content}}
    for (kind, name), value in zip(steps, (content, tool_input, json.dumps({"client": "probe", "model": content}))):
        call("/evaluation", {"agent_name": agent, "stage": "pre", "step": {"type": kind, "name": name, "input": value}, **target},
             {"Authorization": "Bearer " + grant.get("token", "")})


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("conf")
    parser.add_argument("--stream-id", required=True)
    parser.add_argument("command", choices=("send", "control"))
    parser.add_argument("values", nargs="+")
    args = parser.parse_args()
    key = cpa_conf.load(args.conf).get("CPA_AO_API_KEY", "")
    if not key:
        parser.error("CPA_AO_API_KEY is not set in the configuration")
    if args.command == "send":
        run_cases(key, args.stream_id, args.values)
    else:
        control(key, args.stream_id, " ".join(args.values))


if __name__ == "__main__":
    main()
