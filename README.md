# RigPool

RigPool verbindet normale PCs im selben LAN, damit ein großes Sprachmodell
läuft, das auf keinen der PCs allein passt. Gerechnet wird mit unverändertem
[llama.cpp](https://github.com/ggml-org/llama.cpp). RigPool kümmert sich um die
sichere Verbindung, die Speicherprüfung und um Ausfälle.

**Mehr Speicher, nicht mehr Tempo.** Die PCs rechnen bei jedem Token
nacheinander. Passt ein Modell schon auf einen PC, ist es dort allein fast
immer schneller.

## Stand

Version 1 in Entwicklung: **2 PCs, ein Modell, Verbindung von Hand, Chat über die API.**
Windows und Linux, 64 Bit.

Getestet ist bisher mit kleinen Modellen auf der CPU und beiden Rollen auf
einem Rechner. Ein Test mit echten Grafikkarten und zwei PCs im LAN steht noch aus.

Geplant, aber noch nicht enthalten: automatische Suche, Kopplung per kurzem
Code, Web-Oberfläche, 5 PCs, Neuverteilen nach einem Ausfall.

## Einrichten

**Hauptrechner** ist am besten der PC mit der stärksten Grafikkarte. Nur dort
liegt das Modell. Der andere PC ist der **Worker**.

### 1. Auf beiden PCs

1. RigPool bauen (Go 1.26 oder neuer): `go build ./cmd/rigpool`
2. llama.cpp **v1.2.0, Build b13368** von der
   [Release-Seite](https://github.com/ggml-org/llama.cpp/releases/tag/b13368)
   laden und entpacken. Auf beiden PCs derselbe Build, die Variante darf sich
   unterscheiden (CUDA für NVIDIA, Vulkan für AMD und Intel, CPU ohne
   Grafikkarte). Für CUDA zusätzlich das passende `cudart`-Archiv in denselben
   Ordner entpacken.
3. Geräte-ID anzeigen und notieren:

```bash
rigpool id
```

### 2. Auf dem Worker

```bash
rigpool join --main-id ID-DES-HAUPTRECHNERS --llama-dir ORDNER-MIT-LLAMA.CPP --save
```

Fragt die Windows-Firewall nach, nur **private Netzwerke** erlauben. Unter Linux
mit aktiver Firewall TCP-Port 7420 für das eigene LAN freigeben. Für
`ggml-rpc-server` nie eine Freigabe anlegen. **Port 7420 nicht im Router weiterleiten.**

### 3. Auf dem Hauptrechner

```bash
rigpool start --worker 192.168.1.20 --worker-id ID-DES-WORKERS --model modell.gguf --llama-dir ORDNER-MIT-LLAMA.CPP --save
```

RigPool prüft Verbindung, llama.cpp-Version und Speicher, lädt das Modell und
meldet „Bereit“. Beim ersten Mal geht der Anteil des Workers durchs Netz: 10 GB
brauchen über Gigabit-LAN etwa anderthalb Minuten, über WLAN deutlich länger.
Mit `--cache` auf dem Worker geht es beim nächsten Mal schneller.

Dank `--save` reichen danach `rigpool join` und `rigpool start`.

### 4. Chatten

```bash
curl http://127.0.0.1:8080/v1/chat/completions -H "Content-Type: application/json" -d '{"messages":[{"role":"user","content":"Hallo!"}]}'
```

Jedes Programm mit OpenAI-kompatibler API funktioniert, Basis-URL
`http://127.0.0.1:8080/v1`. Für Zugriff von anderen Geräten:
`--api 0.0.0.0:8080 --api-key EIN-LANGER-SCHLÜSSEL`. Diese Verbindung ist nicht verschlüsselt.

## Wenn etwas ausfällt

- `http://127.0.0.1:8080/health` und `/rigpool/status` zeigen, was los ist.
- Fällt der Worker aus, bekommen laufende und neue Anfragen nach spätestens
  etwa 10 Sekunden eine Meldung mit dem Grund. Kommt er zurück, lädt RigPool
  das Modell von selbst neu.
- **Grenze:** Hängt auf dem Worker nur `ggml-rpc-server` fest, etwa wegen eines
  Grafiktreibers, während RigPool dort weiterläuft, gibt es keine Meldung. Dann
  auf dem Worker `rigpool join` neu starten.
- `rigpool start -v` und `rigpool join -v` zeigen die Ausgaben von llama.cpp.

## Speicher

- Der Worker stellt normalerweise seine Grafikkarte bereit, ohne Grafikkarte
  seinen RAM. Beides zusammen: `rigpool join --device CUDA0,CPU`.
- Was in keine Grafikkarte passt, landet im RAM des Hauptrechners und bremst.
- Eine im Prozessor eingebaute Grafikkarte teilt sich den RAM mit dem PC.
  RigPool prüft beides einzeln und kann diesen Speicher doppelt zählen.
- `--ctx` (Standard 8192) braucht ebenfalls Speicher. Passt ein Modell knapp
  nicht, hilft oft ein kleinerer Wert.

## Sicherheit

Der RPC-Teil von llama.cpp hat keinen eigenen Schutz und eine öffentlich
bekannte, noch offene Lücke (CVE-2026-155920). RigPool lässt ihn deshalb nur auf
`127.0.0.1` laufen. Zwischen den PCs läuft alles durch TLS 1.3, und beide Seiten
prüfen die Geräte-ID der anderen.

Kopplung heißt volles Vertrauen: Wer einen der gekoppelten PCs kontrolliert,
kann den anderen angreifen und Chats mitlesen. Nur eigene PCs koppeln.
Einzelheiten stehen im [Design](docs/design-v1.md).

## Entwickeln

```bash
go test ./...
```

Mit echtem llama.cpp:

```bash
RIGPOOL_E2E_LLAMA_DIR=/pfad/zu/llama.cpp RIGPOOL_E2E_MODEL=/pfad/zu/modell.gguf go test -v -run RealLlama ./internal/host
```

## Lizenz

Siehe [LICENSE](LICENSE).
