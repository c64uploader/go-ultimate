// Decode live C64 state from RAM: screen, BASIC, chips, sprites, bitmaps.

package ultimate

import (
	"context"
	"fmt"
	"image"
	"image/draw"

	"github.com/c64uploader/go-ultimate/c64"
	"github.com/c64uploader/go-ultimate/c64/codec"
)

// DebugService reads C64 RAM and decodes it into structured hardware views.
// DebugService reads C64 RAM and decodes it into structured hardware views.
// Mem must be set before calling any DebugService method.
type DebugService struct {
	Mem MemoryReaderWriter // memory backend; defaults to Machine
}

func (d *DebugService) read(ctx context.Context, addr uint16, n int) ([]byte, error) {
	return d.Mem.ReadMemory(ctx, addr, n)
}

// Screen reads screen memory and returns 25 rows of decoded text.
// The base address comes from the VIC-II memory-setup register and CIA2 bank select.
// In bitmap modes the screen memory holds per-cell color data, not character codes;
// in that case Rows is left empty and Mode is set to the active bitmap mode.
func (d *DebugService) Screen(ctx context.Context) (*c64.Screen, error) {
	// Read $D000–$DD01 in one block to get VIC registers, Color RAM, and CIA2.
	ioData, err := d.read(ctx, 0xD000, 3330)
	if err != nil {
		return nil, fmt.Errorf("read C64 I/O area $D000-$DD01: %w", err)
	}

	d011 := ioData[0x11]
	d016 := ioData[0x16]
	vicD018 := ioData[0x18]
	cia2DD00 := ioData[0xD00]
	colorData := ioData[0x800 : 0x800+1000]

	// Determine screen mode.
	bmm := d011&0x20 != 0
	ecm := d011&0x40 != 0
	mcm := d016&0x10 != 0
	var mode c64.ScreenMode
	switch {
	case ecm && !bmm:
		mode = c64.ScreenExtendedColor
	case bmm && !mcm:
		mode = c64.ScreenBitmap
	case bmm && mcm:
		mode = c64.ScreenMulticolorBitmap
	case !bmm && mcm:
		mode = c64.ScreenMulticolorText
	default:
		mode = c64.ScreenText
	}

	bankBase := (3 - int(cia2DD00&3)) * 0x4000
	screenOffset := int((vicD018>>4)&0x0F) * 0x0400
	screenAddr := uint16(bankBase + screenOffset)

	screenData, err := d.read(ctx, screenAddr, 1000)
	if err != nil {
		return nil, fmt.Errorf("read screen memory $%04X: %w", screenAddr, err)
	}

	// $D018 bits 1-3 select the character generator base address (CB).
	// CB=2 ($1000) = uppercase/graphics, CB=3 ($1800) = lowercase/uppercase.
	// The difference is bit 1 (0x02): clear=uppercase, set=lowercase.
	cs := codec.CharsetUppercase
	if vicD018&0x02 != 0 {
		cs = codec.CharsetLowercase
	}

	screen := &c64.Screen{
		RawScreen: screenData,
		RawColor:  colorData,
		Charset:   cs,
		Mode:      mode,
	}

	// In bitmap modes, screen memory holds color data, not character codes.
	if bmm {
		return screen, nil
	}

	rows := make([]string, 25)
	cc := codec.ScreenUppercase
	if cs == codec.CharsetLowercase {
		cc = codec.ScreenLowercase
	}
	for r := range 25 {
		rows[r] = cc.DecodeString(screenData[r*40 : r*40+40])
	}
	screen.Rows = rows
	return screen, nil
}

// BASIC reads tokenized program memory from $0801 and decodes it to source lines.
func (d *DebugService) BASIC(ctx context.Context) ([]c64.BASICLine, error) {
	data, err := d.read(ctx, 0x0801, 4096)
	if err != nil {
		return nil, err
	}
	return c64.DecodeBASICProgram(data), nil
}

// ScreenMode returns the current VIC-II display mode.
func (d *DebugService) ScreenMode(ctx context.Context) (c64.ScreenMode, error) {
	regs, err := d.read(ctx, 0xD011, 6)
	if err != nil {
		return 0, fmt.Errorf("read screen mode registers: %w", err)
	}
	d011 := regs[0]
	d016 := regs[5]

	return screenModeFromRegisters(d011, d016), nil
}

// Charset reads the active character generator dot data (2048 bytes, 256 characters × 8 bytes).
// The address is determined from $D018 bits 1–3 and CIA2 bank select ($DD00).
func (d *DebugService) Charset(ctx context.Context) (*c64.Charset, error) {
	ioData, err := d.read(ctx, 0xD000, 3330)
	if err != nil {
		return nil, fmt.Errorf("read C64 I/O area: %w", err)
	}
	d018 := ioData[0x18]
	cia2DD00 := ioData[0xD00]
	bankBase := (3 - int(cia2DD00&3)) * 0x4000
	charOffset := int((d018>>1)&0x07) * 0x0800
	addr := uint16(bankBase + charOffset)
	data, err := d.read(ctx, addr, 2048)
	if err != nil {
		return nil, fmt.Errorf("read charset at $%04X: %w", addr, err)
	}
	return &c64.Charset{Raw: data}, nil
}

// Sprites reads position, flags, and sprite data for all eight hardware sprites.
func (d *DebugService) Sprites(ctx context.Context) (c64.Sprites, error) {
	ioData, err := d.read(ctx, 0xD000, 3330)
	if err != nil {
		return nil, fmt.Errorf("read C64 I/O area: %w", err)
	}
	vic := ioData[:47]
	cia2DD00 := ioData[0xD00]

	return d.spritesFromState(ctx, vic, cia2DD00)
}

func (d *DebugService) spritesFromState(ctx context.Context, vic []byte, cia2DD00 byte) (c64.Sprites, error) {
	bankBase := (3 - int(cia2DD00&3)) * 0x4000
	screenAddr := uint16(bankBase + int((vic[0x18]>>4)&0x0F)*0x0400)

	ptrs, err := d.read(ctx, screenAddr+0x03F8, 8)
	if err != nil {
		return nil, fmt.Errorf("read sprite pointers at $%04X: %w", screenAddr+0x03F8, err)
	}
	enabled := vic[0x15]
	mc0 := int(vic[0x25]) & 0x0F
	mc1 := int(vic[0x26]) & 0x0F
	bgColor := int(vic[0x21]) & 0x0F
	out := make(c64.Sprites, 8)

	// Determine if any sprite data falls in ROM or I/O space ($A000-$FFFF).
	// The VIC-II always sees RAM at these addresses, but DMA reads return
	// BASIC ROM ($A000-$BFFF), I/O registers ($D000-$DFFF), or KERNAL ROM
	// ($E000-$FFFF). Temporarily reconfigure the 6510 port ($01) to expose
	// the underlying RAM. The caller must pause the C64 before calling
	// this function to prevent crashes when $01 is modified.
	needRemap := false
	for i := range 8 {
		addr := uint16(bankBase + int(ptrs[i])*64)
		if addr >= 0xA000 {
			needRemap = true
			break
		}
	}

	if needRemap {
		old01, err := d.read(ctx, 0x0001, 1)
		if err != nil {
			return nil, fmt.Errorf("read $01 for remap: %w", err)
		}
		// Clear LORAM (bit 0), HIRAM (bit 1), CHAREN (bit 2) to expose
		// all RAM in $A000-$FFFF.
		new01 := old01[0] & 0xF8
		if err := d.Mem.WriteMemory(ctx, 0x0001, []byte{new01}); err != nil {
			return nil, fmt.Errorf("remap $01: %w", err)
		}
		defer func() {
			_ = d.Mem.WriteMemory(ctx, 0x0001, old01)
		}()
	}

	for i := range 8 {
		x := int(vic[i*2]) | int(vic[0x10]>>i&1)<<8
		y := int(vic[i*2+1])
		ptr := int(ptrs[i])
		addr := uint16(bankBase + ptr*64)

		raw, err := d.read(ctx, addr, 64)
		if err != nil {
			return nil, fmt.Errorf("read sprite %d sprite data: %w", i, err)
		}

		out[i] = c64.Sprite{
			Number:      i,
			Enabled:     enabled&(1<<i) != 0,
			X:           x,
			Y:           y,
			Color:       int(vic[0x27+i]) & 0x0F,
			Multicolor:  vic[0x1C]&(1<<i) != 0,
			XExpand:     vic[0x1D]&(1<<i) != 0,
			YExpand:     vic[0x17]&(1<<i) != 0,
			Multicolor0: mc0,
			Multicolor1: mc1,
			BgColor:     bgColor,
			Raw:         raw,
		}
	}
	return out, nil
}

// Screenshot captures the current 320×200 VIC-II display as a PNG image,
// supporting bitmap, standard text, multicolor text, extended-color text, and sprites.
func (d *DebugService) Screenshot(ctx context.Context) (*image.Paletted, error) {
	ioData, err := d.read(ctx, 0xD000, 3330)
	if err != nil {
		return nil, fmt.Errorf("read C64 I/O area $D000-$DD01: %w", err)
	}

	vic := ioData[:0x30]
	d011 := vic[0x11]
	d016 := vic[0x16]
	mode := screenModeFromRegisters(d011, d016)
	var frame *image.Paletted
	if mode == c64.ScreenBitmap || mode == c64.ScreenMulticolorBitmap {
		frame, err = d.bitmapFromState(ctx, vic, ioData[0xD00])
		if err != nil {
			return nil, err
		}
	} else {
		bankBase := (3 - int(ioData[0xD00]&3)) * 0x4000
		screenAddr := uint16(bankBase + int((vic[0x18]>>4)&0x0F)*0x0400)
		charAddr := uint16(bankBase + int((vic[0x18]>>1)&0x07)*0x0800)

		screenData, err := d.read(ctx, screenAddr, 1000)
		if err != nil {
			return nil, fmt.Errorf("read screen data: %w", err)
		}
		colorRAM, err := d.read(ctx, 0xD800, 1000)
		if err != nil {
			return nil, fmt.Errorf("read color RAM: %w", err)
		}
		charsetData, err := d.read(ctx, charAddr, 2048)
		if err != nil {
			return nil, fmt.Errorf("read charset: %w", err)
		}
		bgColors := vic[0x21:0x25]
		frame = c64.DecodeTextScreen(screenData, colorRAM, charsetData, bgColors, mode)
	}

	sprites, err := d.spritesFromState(ctx, vic, ioData[0xD00])
	if err != nil {
		return nil, fmt.Errorf("read sprites: %w", err)
	}
	compositeSprites(frame, sprites)
	return frame, nil
}

// Bitmap decodes the current VIC bitmap screen into a 320×200 image.
// Returns an error if the VIC is not in bitmap mode.
func (d *DebugService) Bitmap(ctx context.Context) (*image.Paletted, error) {
	vic, err := d.read(ctx, 0xD000, 0x30)
	if err != nil {
		return nil, fmt.Errorf("read VIC registers: %w", err)
	}

	cia2, err := d.read(ctx, 0xDD00, 1)
	if err != nil {
		return nil, fmt.Errorf("read CIA2 $DD00: %w", err)
	}
	return d.bitmapFromState(ctx, vic, cia2[0])
}

func screenModeFromRegisters(d011, d016 byte) c64.ScreenMode {
	ecm := d011&0x40 != 0
	bmm := d011&0x20 != 0
	mcm := d016&0x10 != 0

	switch {
	case ecm && !bmm:
		return c64.ScreenExtendedColor
	case bmm && !mcm:
		return c64.ScreenBitmap
	case bmm && mcm:
		return c64.ScreenMulticolorBitmap
	case !bmm && mcm:
		return c64.ScreenMulticolorText
	default:
		return c64.ScreenText
	}
}

func (d *DebugService) bitmapFromState(ctx context.Context, vic []byte, cia2DD00 byte) (*image.Paletted, error) {
	d011 := vic[0x11]
	d016 := vic[0x16]
	d018 := vic[0x18]
	isMulticolor := (d016 & 0x10) != 0

	if (d011 & 0x20) == 0 {
		return nil, fmt.Errorf("machine is not in bitmap mode")
	}

	bankBase := (3 - int(cia2DD00&3)) * 0x4000
	bitmapAddr := uint16(bankBase + int((d018>>3)&1)*0x2000)
	screenAddr := uint16(bankBase + int((d018>>4)&0x0F)*0x0400)

	bgColor := vic[0x21] & 0x0F

	bitmapData, err := d.read(ctx, bitmapAddr, 8000)
	if err != nil {
		return nil, err
	}
	screenColors, err := d.read(ctx, screenAddr, 1000)
	if err != nil {
		return nil, err
	}
	colorRAM, err := d.read(ctx, 0xD800, 1000)
	if err != nil {
		return nil, err
	}

	return c64.DecodeBitmap(bitmapData, screenColors, colorRAM, bgColor, isMulticolor), nil
}

func compositeSprites(frame *image.Paletted, sprites c64.Sprites) {
	for i := range sprites {
		sprite := &sprites[i]
		if !sprite.Enabled {
			continue
		}
		sprite.Transparent = true
		spriteImage, err := sprite.Image()
		if err != nil {
			continue
		}

		// VIC sprite coordinates include the border. The captured frame contains
		// only the 320×200 drawable screen.
		x := sprite.X - 24
		y := sprite.Y - 50
		draw.Draw(frame, image.Rect(x, y, x+spriteImage.Bounds().Dx(), y+spriteImage.Bounds().Dy()), spriteImage, image.Point{}, draw.Over)
	}
}
