# RigPool Version 1: Design

Stand: 2026-12-23. Gilt für llama.cpp v1.2.0 (Build b13368). Vorausraten kam
später dazu und hat ein [eigenes Dokument](design-speculation.md).

## Ziel

Zwei PCs im selben LAN legen ihren Speicher zusammen, damit ein GGUF-Modell
läuft, das auf keinen der beiden allein passt. Bedient wird es über eine
OpenAI-kompatible API auf dem Hauptrechner.

RigPool verspricht **mehr Speicher, nicht mehr Tempo**. Die PCs rechnen bei
jedem Token nacheinander.

**Nicht in V1:** automatische Suche, Kopplung per kurzem Code, Web-Oberfläche,
mehr als ein Worker, automatisches Neuverteilen, Herunterladen von llama.cpp
oder Modellen.

## Ansätze

| Ansatz | Vorteil | Nachteil |
|---|---|---|
| **A. Agent mit eigenem TLS-Tunnel, llama.cpp unverändert (gewählt)** | Offizielle Binaries, gleiche Technik auf Windows und Linux, RPC-Port bleibt auf `127.0.0.1` | RigPool muss den Datenstrom weiterreichen |
| B. RPC-Port im LAN, Absicherung nur per Firewall | Wenig Code | Braucht Adminrechte, keine Verschlüsselung, IP ist kein Ausweis |
| C. WireGuard oder SSH darunter | Bewährte Kryptografie | Auf Windows Zusatzsoftware oder Adminrechte, schlechte Einrichtung |

**Sprache: Go.** Eine einzelne Datei ohne Laufzeitumgebung für Windows und
Linux, TLS 1.3 und HTTP in der Standardbibliothek, einfaches Cross-Compiling.
Python bräuchte eine Laufzeit auf jedem PC. Rust ginge ebenso, wäre für
Prozessaufsicht und Netzwerk aber mehr Aufwand ohne Gewinn, weil llama.cpp rechnet.

## Aufbau

```
Hauptrechner (rigpool start)                Worker (rigpool join)
┌──────────────────────────────┐            ┌─────────────────────────────┐
│ API 127.0.0.1:8080           │            │                             │
│   │                          │            │                             │
│ llama-server (127.0.0.1)     │            │ ggml-rpc-server (127.0.0.1) │
│   │ --rpc 127.0.0.1:x        │            │   ▲                         │
│ Tunnel ──────────────────────┼─ TLS 1.3 ──┼─ Agent :7420                │
│ Herzschlag ──────────────────┼─ TLS 1.3 ──┼─ Status                     │
└──────────────────────────────┘            └─────────────────────────────┘
```

Ein Port, zwei Protokolle, getrennt per ALPN: `rigpool-ctl/1` (HTTP und JSON:
Status, Sitzung starten) und `rigpool-rpc/1` (roher RPC-Datenstrom).

## Sicherheit

`ggml-rpc-server` hat weder Anmeldung noch Verschlüsselung. CVE-2026-155920
(Speicherzugriff ohne Anmeldung) ist bei Redaktionsschluss in keinem Release behoben.
RigPool macht RPC deshalb nicht sicher, sondern **unerreichbar für Fremde**:

- `ggml-rpc-server` und `llama-server` lauschen nur auf `127.0.0.1`.
- Jeder PC hat einen eigenen Schlüssel. Seine Geräte-ID ist der auf 160 Bit
  gekürzte SHA-256 des öffentlichen Schlüssels. Beide Seiten tragen die ID der
  jeweils anderen ein. Wer eine andere ID hat, wird im TLS-Handshake abgewiesen.
- Der Agent nimmt nur Verbindungen aus privaten Adressbereichen an.
- `--split-mode layer`, `GGML_RPC_NO_COMM=1` und `GGML_RPC_NO_RDMA=1` sind fest
  gesetzt, weil llama.cpp sonst Verbindungen am Tunnel vorbei öffnen kann.
- Die API lauscht auf `127.0.0.1`. Für jede andere Adresse ist ein API-Schlüssel Pflicht.

**Grenzen:** Kopplung bedeutet volles Vertrauen. Ein übernommener Hauptrechner
kann den Worker übernehmen, ein übernommener Worker kann mitlesen und Antworten
verfälschen. Programme, die bereits auf einem der PCs laufen, sind ebenfalls
nicht ausgesperrt.

## Ablauf beim Start

1. Worker erreichbar, Geräte-ID richtig?
2. Gleicher llama.cpp-Commit auf beiden PCs? llama.cpp prüft selbst nur die Protokollversion.
3. Worker startet einen frischen `ggml-rpc-server`.
4. Taucht das RPC-Gerät wirklich in `--list-devices` auf? `llama-server` lässt
   fehlende Worker sonst still weg und rechnet lokal.
5. Passt es? `llama-fit-params` plant die Verteilung. RigPool prüft das Ergebnis
   gegen den wirklich freien Speicher beider PCs, weil llama.cpp den RAM des
   Hauptrechners als unbegrenzt annimmt und Linux-CPU-Worker den gesamten RAM als frei melden.
6. `llama-server` startet mit genau diesem Plan.

## Ausfall

Gemessen mit echtem llama.cpp:

| Ereignis | llama.cpp allein | RigPool V1 |
|---|---|---|
| Worker beim Start weg | startet still ohne ihn | wartet und sagt, welcher PC fehlt |
| Worker-Prozess stirbt | `llama-server` bricht ab | API meldet 503 mit Grund, Neustart |
| Worker eingefroren oder Kabel gezogen | hängt endlos, `/health` bleibt `ok` | Herzschlag schlägt nach etwa 10 s an, 503 mit Grund |
| Hauptrechner weg | Worker kann blockiert bleiben | Worker gibt den Speicher nach 15 s frei |

Kommt der Worker zurück, lädt RigPool das Modell von selbst neu.
