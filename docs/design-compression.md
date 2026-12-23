# Kompression zwischen den PCs: Design

Stand: 2026-12-23. Gilt für llama.cpp v1.2.0 (Build b13368).

## Was übertragen wird

Nach der letzten Schicht eines PCs geht je Token ein Vektor aus Kommazahlen
(float32) zum nächsten PC, die Aktivierung. Dazu kommen die Token-Embeddings
vom Hauptrechner zur ersten Schicht.

## Ansätze

| Ansatz | Vorteil | Nachteil |
|---|---|---|
| **A. Umrechnen als Schritt im Rechengraphen (gewählt)** | Läuft auf der Grafikkarte vor der Kopie in den RAM. Worker und RPC-Protokoll bleiben unverändert, weil Umrechnen ein normaler Rechenschritt ist. | Änderung an llama.cpp auf dem Hauptrechner |
| B. Im TLS-Tunnel von RigPool | llama.cpp bliebe unverändert | Erst nach der Kopie in den RAM, auf der CPU. RigPool müsste das RPC-Protokoll mitlesen und verstehen. |
| C. Neuer RPC-Befehl | Volle Kontrolle | Änderung auf allen PCs, eigenes Protokoll |

## Umsetzung

An jeder Grenze zwischen zwei Geräten kommen zwei Schritte dazu: Das sendende
Gerät rechnet in das kleine Format um, das empfangende zurück. llama.cpp kopiert
dazwischen von selbst nur noch das kleine Format.

- **float16:** vorher durch 64 geteilt, danach wieder malgenommen. Manche Modelle
  haben einzelne Werte über 65504, der größten Zahl in float16. Ohne diesen
  Schritt würden sie unendlich.
- **int8:** das Format `Q8_0` von llama.cpp, Blöcke aus 32 Werten mit einem
  eigenen Skalierungsfaktor.
- Kann ein Gerät das Format nicht umrechnen, nimmt die Änderung das nächst
  größere.
- Zwischen zwei Geräten im selben PC wird nicht umgerechnet.
- Unkomprimiert bleibt eine Grenze, an der es mehr Daten statt weniger gäbe:
  wenn ein Teil der Schicht davor auf einem anderen Gerät liegt (häufig bei
  MoE-Modellen), bei Modellen mit Deepstack-Eingabe und bei einzelnen Bauarten,
  die nach der Übergabestelle noch weiterrechnen (Nemotron-H, HRM-Text,
  Cohere-ASR, Metis16).
- Gemeldet wird erst nach einem Blick in den fertigen Rechengraphen. Der Status
  von RigPool zeigt deshalb, was wirklich benutzt wird.

Eingestellt wird es je Gerät über die Umgebungsvariable `LLAMA_RPC_COMPRESS`,
die nur RigPool setzt. Ohne sie ist der Rechengraph derselbe wie im Original.

## Die Regel

Beide PCs lesen aus, ob sie per WLAN oder Kabel verbunden sind und wie schnell.
Es gilt die langsamere Verbindung: ab 10 Gbit/s aus, bei 1 Gbit/s float16, bei
WLAN int8. Ergänzt um die Fälle dazwischen: 2,5 und 5 Gbit/s wie 1 Gbit/s,
100 Mbit/s wie WLAN, unbekannt wie 1 Gbit/s.

## Was nicht komprimiert wird

- **Logits:** Liegt die Ausgabeschicht auf einem Worker, schickt er je erzeugtem
  Token für jeden Eintrag im Wortschatz einen float32 zurück, bei 128.000
  Einträgen 0,5 MiB. Das ist mehr als die Aktivierung eines Tokens. Es entfällt,
  wenn die Grafikkarte des Hauptrechners die letzten Schichten rechnet, und
  immer beim Vorausraten.
- **Aufmerksamkeitsmaske:** je Prompt-Token 2 Byte für jeden belegten Platz im
  Kontext. Bei langen Kontexten wird sie so groß wie die Aktivierungen, die
  Ersparnis insgesamt ist dann kleiner als in der Tabelle im README.
- **Gewichte** beim Laden. Sie sind schon quantisiert.

## Test

`TestRealCompression` teilt ein echtes Modell mitten in den Schichten und
vergleicht je Format die Wahrscheinlichkeiten der ersten Token mit denen ohne
Kompression, außerdem die Datenmenge. Das Modell ist dabei nicht quantisiert.
Bei quantisierten Modellen rundet die CPU ihre eigenen Zwischenergebnisse so
grob, dass schon eine andere Stapelgröße größere Unterschiede macht.

Zusätzlich einmalig gemessen: die Datenmenge mit 153 Bauarten als winzige
Zufallsmodelle. Keine überträgt mit Kompression nennenswert mehr als ohne.

Nicht getestet: echte Grafikkarten, echte WLAN-Strecken und Modelle mit sehr
großen Aktivierungen.
