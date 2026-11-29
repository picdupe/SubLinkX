package settings

import (
	"fmt"
	"sublink/models"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

func UpdateAdminAccount(username string, password string) error {
	if username == "" && password == "" {
		return fmt.Errorf("username or password is required")
	}
	if password != "" && (len(password) < 8 || len(password) > 72) {
		return fmt.Errorf("password must be between 8 and 72 bytes")
	}

	var user models.User
	if err := models.DB.First(&user).Error; err != nil {
		return fmt.Errorf("find administrator account: %w", err)
	}

	updates := map[string]any{"token_version": gorm.Expr("token_version + 1")}
	if username != "" {
		updates["username"] = username
	}
	if password != "" {
		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return err
		}
		updates["password"] = string(hash)
	}
	return models.DB.Model(&user).Updates(updates).Error
}
