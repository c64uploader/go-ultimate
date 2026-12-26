package main

import (
	"context"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"

	"github.com/c64uploader/go-ultimate/c64"
	"github.com/spf13/cobra"
)

func newScreenCmd() *cobra.Command {
	var hex bool

	cmd := &cobra.Command{
		Use:   "screen",
		Short: "Read the current 25×40 screen text",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			screen, err := client.Debug.Screen(ctx)
			if err != nil {
				return err
			}

			if hex {
				fmt.Print(screen.HexDump(c64.HexScreen | c64.HexPETSCII | c64.HexColor))
				return nil
			}

			fmt.Print(screen.Dump())
			return nil
		},
	}

	cmd.Flags().BoolVar(&hex, "hex", false, "Show screen-codes: and petscii: hex dumps for non-empty rows")
	return cmd
}

func newBasicCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "basic",
		Short: "Read tokenized BASIC program from RAM",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			lines, err := client.Debug.BASIC(context.Background())
			if err != nil {
				return err
			}
			for _, line := range lines {
				fmt.Printf("%d %s\n", line.Number, line.Content)
			}
			return nil
		},
	}
}

func newScreenModeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "screenmode",
		Short: "Show VIC-II display mode and character set",
		Long: `Read VIC-II registers and report the current display mode
and active character set.

Displays the mode name, the VIC register values that determine
it, and whether the lowercase/uppercase or uppercase/graphics
character set is active.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()

			mode, err := client.Debug.ScreenMode(ctx)
			if err != nil {
				return err
			}

			// Read VIC-II registers $D011–$D018 for display
			regs, err := client.Machine.ReadMemory(ctx, 0xD011, 8)
			if err != nil {
				return err
			}
			d011 := regs[0]
			d016 := regs[5]
			d018 := regs[7]

			// $D018 bit 1 (value $02) selects the character generator:
			//   0 = uppercase/graphics set  (character base $1000)
			//   1 = lowercase/uppercase set (character base $1800)
			cbBit := (d018 >> 1) & 1
			charsetName := "uppercase/graphics"
			if cbBit == 1 {
				charsetName = "lowercase/uppercase"
			}

			fmt.Printf("Mode:         %s\n", mode)
			fmt.Printf("Char set:     %s ($D018 bit1=%d)\n", charsetName, cbBit)
			fmt.Printf("$D011:        $%02X  (bit5=BMM=%d  bit6=ECM=%d)\n", d011, (d011>>5)&1, (d011>>6)&1)
			fmt.Printf("$D016:        $%02X  (bit4=MCM=%d)\n", d016, (d016>>4)&1)
			fmt.Printf("$D018:        $%02X  (bit1=CB=%d  nibble4-7=screen=$%X000)\n", d018, cbBit, d018>>4)
			return nil
		},
	}
}

func newSpritesCmd() *cobra.Command {
	var outDir string
	var all bool
	var transparent bool

	cmd := &cobra.Command{
		Use:   "sprites",
		Short: "Show all 8 hardware sprites or dump active sprites to PNG",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Pause the C64 before reading sprites. The $01 remap in
			// Debug.Sprites() (needed when sprite data is in I/O or ROM
			// space) could crash a running game.
			_ = client.Machine.Pause(context.Background())
			defer func() { _ = client.Machine.Resume(context.Background()) }()

			sprites, err := client.Debug.Sprites(context.Background())
			if err != nil {
				return err
			}

			if outDir != "" {
				if err := os.MkdirAll(outDir, 0755); err != nil {
					return fmt.Errorf("create directory %s: %w", outDir, err)
				}
				saved := 0
				for _, s := range sprites {
					if s.Enabled || all {
						s.Transparent = transparent
						img, err := s.Image()
						if err != nil {
							return fmt.Errorf("render sprite %d: %w", s.Number, err)
						}
						filename := filepath.Join(outDir, fmt.Sprintf("sprite_%d.png", s.Number))
						f, err := os.Create(filename)
						if err != nil {
							return fmt.Errorf("create %s: %w", filename, err)
						}
						if err := png.Encode(f, img); err != nil {
							_ = f.Close()
							return fmt.Errorf("encode %s: %w", filename, err)
						}
						_ = f.Close()
						fmt.Printf("✓ Saved sprite %d to %s\n", s.Number, filename)
						saved++
					}
				}
				if saved == 0 {
					fmt.Println("No active sprites to dump. (Tip: Use -a/--all to dump all 8 hardware sprites, or use 'c64ctl charset -o' for tile-based graphics)")
				}
				return nil
			}

			for _, s := range sprites {
				if s.Enabled || all {
					fmt.Printf("Sprite %d: X=%3d Y=%3d Color=%d MC=%v XExp=%v YExp=%v Enabled=%v\n",
						s.Number, s.X, s.Y, s.Color, s.Multicolor, s.XExpand, s.YExpand, s.Enabled)
				}
			}
			return nil
		},
	}

	cmd.Flags().StringVarP(&outDir, "out", "o", "", "Directory to save sprite PNG images")
	cmd.Flags().BoolVarP(&all, "all", "a", false, "Include disabled hardware sprites")
	cmd.Flags().BoolVarP(&transparent, "transparent", "t", false, "Use transparent background instead of VIC background color")
	return cmd
}

func newScreenshotCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "screenshot <file.png>",
		Short: "Grab screen as PNG (supports bitmap, text, and multicolor modes)",
		Long: `Capture the current VIC-II display (bitmap, standard text, or multicolor text)
and save it as a 320×200 PNG image.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			outFile := args[0]

			if err := client.Machine.Pause(ctx); err != nil {
				return fmt.Errorf("pause C64: %w", err)
			}
			img, err := client.Debug.Screenshot(ctx)
			resumeErr := client.Machine.Resume(ctx)
			if err != nil {
				if resumeErr != nil {
					return fmt.Errorf("screenshot: %w (resume C64: %v)", err, resumeErr)
				}
				return fmt.Errorf("screenshot: %w", err)
			}
			if resumeErr != nil {
				return fmt.Errorf("resume C64: %w", resumeErr)
			}

			f, err := os.Create(outFile)
			if err != nil {
				return fmt.Errorf("create %s: %w", outFile, err)
			}
			defer func() { _ = f.Close() }()

			if err := png.Encode(f, img); err != nil {
				return fmt.Errorf("encode PNG: %w", err)
			}

			fmt.Printf("✓ Saved screenshot to %s\n", outFile)
			return nil
		},
	}

	return cmd
}

func newCharsetCmd() *cobra.Command {
	var outFile string

	cmd := &cobra.Command{
		Use:   "charset",
		Short: "Dump active character set to PNG image sheet",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			cs, err := client.Debug.Charset(ctx)
			if err != nil {
				return err
			}

			if outFile != "" {
				mode, _ := client.Debug.ScreenMode(ctx)
				var img image.Image
				if mode == c64.ScreenMulticolorText {
					bgColors, err := client.Machine.ReadMemory(ctx, 0xD021, 3)
					var bg0, bg1, bg2 c64.Color
					if err == nil && len(bgColors) >= 3 {
						bg0 = c64.Color(bgColors[0] & 0x0F)
						bg1 = c64.Color(bgColors[1] & 0x0F)
						bg2 = c64.Color(bgColors[2] & 0x0F)
					}
					img = cs.MulticolorImageMap(bg0, bg1, bg2, c64.ColorWhite)
				} else {
					img = cs.ImageMap(c64.ColorWhite, c64.ColorBlack)
				}

				f, err := os.Create(outFile)
				if err != nil {
					return fmt.Errorf("create %s: %w", outFile, err)
				}
				defer f.Close()

				if err := png.Encode(f, img); err != nil {
					return fmt.Errorf("encode %s: %w", outFile, err)
				}
				fmt.Printf("✓ Saved charset sheet (256x64) to %s\n", outFile)
				return nil
			}

			fmt.Println("Active character set read (2048 bytes). Use -o <file.png> to save 256x64 character map.")
			return nil
		},
	}

	cmd.Flags().StringVarP(&outFile, "out", "o", "", "Save 256-character grid as PNG sheet")
	return cmd
}
