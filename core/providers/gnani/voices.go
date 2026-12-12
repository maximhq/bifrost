package gnani

import "slices"

// Voice names are case-sensitive and each belongs to one Timbre generation.
func isTimbreVoice(model, voice string) bool {
	switch model {
	case "timbre-v2.5":
		return slices.Contains([]string{
			"Ambuja", "Asmita", "Bhavna", "Brinda", "Chitra", "Deepak", "Devika",
			"Dhruva", "Falak", "Girish", "Hemraj", "Ishaan", "Jalaj", "Jwala",
			"Kaveri", "Kavin", "Kirra", "Lavanya", "Lehara", "Mehuli", "Nalini",
			"Noopur", "Omkar", "Poorvi", "Pranav", "Reshma", "Riyaan", "Roopesh",
			"Saanvi", "Shlok", "Suhana", "Trisha", "Trupti", "Urmila", "Varuni",
			"Vedika", "Veera", "Vikrant", "Yashvi", "Yukti", "Zahira", "Zayan",
		}, voice)
	case "timbre-v3.0":
		return slices.Contains([]string{
			"Anitasingh", "Arko", "Avinash", "Chetana", "Devansh", "Harshad", "Kalpana",
			"Lakshmi", "Lakshmidevi", "Mahendra", "Manjunath", "Neelam", "Nitin", "Prakash",
			"Priyasharm", "Rahulmehta", "Rajeev", "Rajni", "Rakesh", "Rekha", "Riyaa",
			"Santosh", "Shivani", "Shruthi", "Shubham", "Sneha", "Sohini", "Sunaina",
			"Swathi", "Tarika", "Vasudha", "Vikramdasu", "Vinod", "Yashraj",
		}, voice)
	default:
		return false
	}
}
