package engine

import (
	"image"
	"os"
	"strconv"
	"testing"

	"recogn/internal/db"
)

type cgoBenchmarkCase struct {
	eng      *Engine
	imgBytes []byte
	src      image.Image
	face     Face
	aligned  *image.NRGBA
	emb      []float32
}

func setupCGOBenchmark(b *testing.B, concurrency int) cgoBenchmarkCase {
	b.Helper()
	return setupCGOBenchmarkWithThreads(b, concurrency, 1)
}

func setupCGOBenchmarkWithThreads(b *testing.B, concurrency, intraOpThreads int) cgoBenchmarkCase {
	b.Helper()
	if os.Getenv("RECOGN_DATASET") == "" {
		b.Skip("set RECOGN_DATASET=1 to run real-model benchmarks")
	}
	const det = "../../models/det_10g.onnx"
	const emb = "../../models/w600k_r50.onnx"
	eng, err := NewWithConcurrencyAndThreads(det, emb, 0.45, concurrency, intraOpThreads)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(eng.Close)

	imgs := datasetImages(b)
	if len(imgs) == 0 {
		b.Skip("no dataset images found")
	}
	imgBytes, err := os.ReadFile(imgs[0])
	if err != nil {
		b.Fatal(err)
	}
	src, err := decodeLimited(imgBytes)
	if err != nil {
		b.Fatal(err)
	}
	faces, err := eng.inf.detectFromImage(src)
	if err != nil {
		b.Fatal(err)
	}
	face, ok := LargestFace(faces)
	if !ok {
		b.Skip("benchmark image has no face")
	}
	aligned, err := alignFaceFromImage(src, face)
	if err != nil {
		b.Fatal(err)
	}
	embedding, err := eng.inf.embedImage(aligned)
	if err != nil {
		b.Fatal(err)
	}

	database, err := db.Open("../../data/faces.db")
	if err != nil {
		b.Fatal(err)
	}
	defer database.Close()
	people := database.People()
	known := make([]KnownPerson, 0, len(people))
	for _, p := range people {
		kp := KnownPerson{ID: p.ID, Name: p.Name}
		for _, ph := range p.Photos {
			if len(ph.Embedding) > 0 {
				kp.Embeddings = append(kp.Embeddings, ph.Embedding)
			}
		}
		known = append(known, kp)
	}
	eng.SetKnown(known)
	return cgoBenchmarkCase{eng: eng, imgBytes: imgBytes, src: src, face: face, aligned: aligned, emb: embedding}
}

func BenchmarkCGODetect(b *testing.B) {
	bc := setupCGOBenchmark(b, 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := bc.eng.inf.detectFromImage(bc.src); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCGOAlign(b *testing.B) {
	bc := setupCGOBenchmark(b, 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := alignFaceFromImage(bc.src, bc.face); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCGOEmbed(b *testing.B) {
	bc := setupCGOBenchmark(b, 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := bc.eng.inf.embedImage(bc.aligned); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCGOMatch(b *testing.B) {
	bc := setupCGOBenchmark(b, 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bc.eng.bestPerPerson(bc.emb)
	}
}

func BenchmarkCGORecognize(b *testing.B) {
	bc := setupCGOBenchmark(b, 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := bc.eng.Recognize(bc.imgBytes); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCGORecognizeParallel(b *testing.B) {
	bc := setupCGOBenchmark(b, defaultConcurrency)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := bc.eng.Recognize(bc.imgBytes); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkCGOIntraOp(b *testing.B) {
	for _, threads := range []int{2, 4} {
		name := strconv.Itoa(threads)
		b.Run("detect/threads="+name, func(b *testing.B) {
			bc := setupCGOBenchmarkWithThreads(b, 1, threads)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := bc.eng.inf.detectFromImage(bc.src); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("embed/threads="+name, func(b *testing.B) {
			bc := setupCGOBenchmarkWithThreads(b, 1, threads)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := bc.eng.inf.embedImage(bc.aligned); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("recognize/threads="+name, func(b *testing.B) {
			bc := setupCGOBenchmarkWithThreads(b, 1, threads)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := bc.eng.Recognize(bc.imgBytes); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCGORecognizeParallelIntraOp(b *testing.B) {
	for _, tc := range []struct {
		concurrency int
		threads     int
	}{{4, 2}, {2, 4}} {
		name := "runs=" + strconv.Itoa(tc.concurrency) + "/threads=" + strconv.Itoa(tc.threads)
		b.Run(name, func(b *testing.B) {
			bc := setupCGOBenchmarkWithThreads(b, tc.concurrency, tc.threads)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if _, err := bc.eng.Recognize(bc.imgBytes); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
