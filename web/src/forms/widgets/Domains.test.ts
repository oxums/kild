import { describe, expect, it } from "vitest";
import { hostPort, pageHost, portStateOf, routeErrorOf, tcpHost, withProxy } from "./Domains";
import type { RouteError, RoutePort } from "@/api/types";

describe("TCP/UDP addresses (D98)", () => {
  it("shows a .localhost base as localhost, or as the dashboard's host when others can reach it", () => {
    expect(tcpHost("tcp.kild.localhost", "", "")).toBe("localhost");
    expect(tcpHost("tcp.kild.localhost", "", "192.168.1.20")).toBe("192.168.1.20");
    expect(tcpHost("tcp.example.com", "", "192.168.1.20")).toBe("tcp.example.com");
    expect(tcpHost("tcp.kild.localhost", " 10.0.0.5 ", "192.168.1.20")).toBe("10.0.0.5");
  });
  it("ignores loopback dashboard hosts", () => {
    for (const h of ["localhost", "kild.localhost", "127.0.0.1", "[::1]", ""]) expect(pageHost(h)).toBe("");
    expect(pageHost("Kild.Example.com")).toBe("kild.example.com");
    expect(pageHost("[2001:db8::1]")).toBe("2001:db8::1");
  });
  it("brackets IPv6 literals in host:port", () => {
    expect(hostPort("2001:db8::1", 25565)).toBe("[2001:db8::1]:25565");
    expect(hostPort("[::1]", 1)).toBe("[::1]:1");
    expect(hostPort("localhost", 25565)).toBe("localhost:25565");
  });
  it("finds a port's state and toggles the PROXY header", () => {
    const ports = [{ kind: "tcp", port: 28221, state: "listening" } as RoutePort];
    expect(portStateOf({ kind: "tcp", host: "tcp.x", port: 25565, publicPort: 28221 }, ports)?.state).toBe("listening");
    expect(portStateOf({ kind: "udp", host: "udp.x", port: 25565, publicPort: 28221 }, ports)).toBeUndefined();
    expect(portStateOf({ kind: "tcp", host: "tcp.x", port: 25565 }, ports)).toBeUndefined();
    const on = withProxy({ kind: "tcp", host: "tcp.x", port: 1 }, true);
    expect(on.proxyProtocol).toBe(true);
    expect("proxyProtocol" in withProxy(on, false)).toBe(false);
  });
});

describe("route errors", () => {
  const errs = [{ kind: "http", port: 0, message: "function down" } as RouteError, { kind: "http", port: 8080, message: "port down" } as RouteError];
  it("match a service's web domain by its port", () => {
    expect(routeErrorOf({ kind: "generated", host: "a.x" }, errs, 8080)).toBe("port down");
    expect(routeErrorOf({ kind: "generated", host: "a.x" }, errs.slice(0, 1), 8080)).toBeUndefined();
  });
  it("match a function's web domain by port 0 (it has no port)", () => {
    expect(routeErrorOf({ kind: "generated", host: "a.x" }, errs, 0, true)).toBe("function down");
    expect(routeErrorOf({ kind: "custom", host: "a.x" }, errs.slice(1), undefined, true)).toBeUndefined();
    // a process-tier function may still report its PORT
    expect(routeErrorOf({ kind: "generated", host: "a.x" }, errs.slice(1), 8080, true)).toBe("port down");
  });
});
