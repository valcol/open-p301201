# Telink Companion MCU UART Protocol (`/dev/ttyS0`)

The Open-P301201 Pet Camera delegates motorized pan (0–270°), treat launching, and the food-hopper lid sensor to an onboard **Telink `E95KJ62-MAIN`** MCU connected to the Ingenic T31 via `/dev/ttyS0`.

## Link Parameters

- **Device**: `/dev/ttyS0`
- **Framing**: `115200 8N1`, raw binary (no echo, no canonical mode, no flow control)
- **Integrity**: Raw Telink HCI Gateway packets — **no checksum and no byte escaping**

---

## Host → MCU Commands (`E9 FF <op> [payload...]`)

| Command (Hex) | Description | Payload / Notes |
|---|---|---|
| `E9 FF CC` | Query MCU firmware version | Returns ASCII string (e.g. `V1.0.6_202601071803`) |
| `E9 FF C4` | Query treat hopper cover sensor | Returns `00` (closed) or `01` (open) |
| `E9 FF C3 <count>` | Throw treats | `<count>` = `0x01` .. `0x05`; blocked by MCU if cover is open |
| `E9 FF C0` | PTZ pan Left (continuous) | Runs until `C2` or mechanical limit |
| `E9 FF C1` | PTZ pan Right (continuous) | Runs until `C2` or mechanical limit |
| `E9 FF C2` | PTZ stop | Stops continuous pan |
| `E9 FF CD <lo> <hi>` | PTZ move to absolute angle | Little-endian `uint16` in **centi-degrees** (`0..27000` = `0.00°..270.00°`, center `135°` = `0x34BC`) |
| `E9 FF CF` | Query PTZ angle & motion state | Returns `<cdeg:u16LE> <moving:u8>` |
| `E9 FF C5` | Query PTZ mechanical border | Returns border state byte |

---

## MCU → Host Responses (`<len:u16LE> 91 <op> [payload...]`)

Every response starts with a 16-bit little-endian body length (`len`), followed by packet type `0x91`, the echoed opcode (`op`), and `len - 2` payload bytes:

| Response Example (Hex) | Meaning |
|---|---|
| `15 00 91 CC 56 31 2E 30 ...` | MCU version string |
| `03 00 91 C4 00` | Food cover closed (`01` = open) |
| `03 00 91 C3 01` | Treat throw succeeded (`00` = failed) |
| `05 00 91 CF BC 34 00` | PTZ angle = `0x34BC` = `13500` (`135.00°`), moving = `0` |
| `03 00 91 D0 00` | Async PTZ motion stopped event (`01` = moving) |
